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
	return ChunkID(source)
}

func (s *State) initDebugLib() *Table {
	dbg := s.newLibTable(0, 16)
	if dbg == nil {
		return nil
	}
	pinDbg := s.pinRuntime(TableValue(dbg))
	defer s.unpinRuntime(pinDbg)

	s.registerStdFunc(dbg, stdBuiltinDebugGetInfo)
	s.registerStdFunc(dbg, stdBuiltinDebugTraceback)
	s.registerStdFunc(dbg, stdBuiltinDebugGetLocal)
	s.registerStdFunc(dbg, stdBuiltinDebugSetLocal)
	s.registerStdFunc(dbg, stdBuiltinDebugGetUpvalue)
	s.registerStdFunc(dbg, stdBuiltinDebugSetUpvalue)
	s.registerStdFunc(dbg, stdBuiltinDebugUpvalueID)
	s.registerStdFunc(dbg, stdBuiltinDebugUpvalueJoin)
	s.registerStdFunc(dbg, stdBuiltinDebugGetMetatable)
	s.registerStdFunc(dbg, stdBuiltinDebugSetMetatable)
	s.registerStdFunc(dbg, stdBuiltinDebugGetRegistry)
	s.registerStdFunc(dbg, stdBuiltinDebugGetUserValue)
	s.registerStdFunc(dbg, stdBuiltinDebugSetUserValue)
	s.registerStdFunc(dbg, stdBuiltinDebugSetHook)
	s.registerStdFunc(dbg, stdBuiltinDebugGetHook)
	s.registerStdFunc(dbg, stdBuiltinDebugDebug)
	if s.memExceeded {
		return nil
	}
	return dbg
}

// getOrCreateHookTable returns registry._HOOKKEY, lazily creating a weak-key table with itself
// as its own metatable (matching PUC-Rio ldblib.c:checkstack/makemask/db_sethook).
func (s *State) getOrCreateHookTable() (*Table, error) {
	reg := s.registry()
	key := s.intern.Intern("_HOOKKEY")
	if v := reg.RawGetStr(s, key); v.IsTable() {
		return s.asTable(v), nil
	}
	if s.memCtrl {
		if err := s.checkMem(256); err != nil {
			return nil, err
		}
	}
	ht := s.NewDictTable(4)
	pinHT := s.pinRuntime(TableValue(ht))
	defer s.unpinRuntime(pinHT)
	ht.RawSetStr(s, s.intern.tm(TMMode), StringValue(s.intern.Intern("k")))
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

func (s *State) syncHookKey(th *Thread, hookVal Value) (*Table, error) {
	if th == nil {
		return nil, nil
	}
	ht, err := s.getOrCreateHookTable()
	if err != nil {
		return nil, err
	}
	if err := ht.RawSet(s, ThreadValue(th), hookVal); err != nil {
		return nil, err
	}
	return ht, nil
}

func (s *State) lookupLuaHook(th *Thread) Value {
	if th == nil {
		return NilValue()
	}
	if v := s.registry().RawGetStr(s, s.intern.Intern("_HOOKKEY")); v.IsTable() {
		return s.asTable(v).RawGet(s, ThreadValue(th))
	}
	return NilValue()
}

func (s *State) topFrameIsNative(th *Thread, fn *NativeFunc) bool {
	if fn == nil || th == nil || th.nframe <= 0 {
		return false
	}
	top := &th.framesSlice(s.arena)[th.nframe-1]
	return top.kind == frameNative && top.nativeFn.isNative() && s.asNative(top.nativeFn) == fn
}

func optThreadArg(s *State, args []Value) (*Thread, int) {
	if len(args) > 0 && args[0].IsThread() {
		return s.asThread(args[0]), 1
	}
	return s.cur(), 0
}

// Traceback returns a Lua 5.5 formatted stack traceback for th (or the active thread
// when th is nil), matching PUC-Rio luaL_traceback(L, L1, msg, level).
func (s *State) Traceback(th *Thread, msg string, level int) string {
	if th == nil {
		th = s.cur()
	}
	if th == nil {
		return ""
	}
	return s.formatTraceback(th, msg, msg != "", level)
}

func (s *State) formatTraceback(th *Thread, msg string, hasMsg bool, level int) string {
	tb, _ := s.formatTracebackWithCancel(th, msg, hasMsg, level, "", nil)
	return tb
}

// findField searches table t (up to depth levels) for a string-keyed entry raw-equal to target
// (matching PUC-Rio lauxlib.c:47-68).
func (s *State) findField(t *Table, target Value, depth int) (string, bool) {
	if depth <= 0 || t == nil {
		return "", false
	}
	k := NilValue()
	for {
		nk, nv, err := t.Next(s, k)
		if err != nil || nk.IsNil() {
			return "", false
		}
		k = nk
		if nk.IsString() {
			if s.RawEqual(nv, target) {
				return s.strOf(nk), true
			}
			if depth > 1 && nv.IsTable() {
				if sub, ok := s.findField(s.asTable(nv), target, depth-1); ok {
					return s.strOf(nk) + "." + sub, true
				}
			}
		}
	}
}

// globalFuncName searches registry._LOADED (depth 2) for target, stripping a leading "_G."
// (matching PUC-Rio lauxlib.c:74-93 pushglobalfuncname).
func (s *State) globalFuncName(target Value) (string, bool) {
	if target.IsNil() {
		return "", false
	}
	reg := s.registry()
	if reg == nil {
		return "", false
	}
	loaded := reg.RawGetGoString(s, "_LOADED")
	if !loaded.IsTable() {
		return "", false
	}
	name, ok := s.findField(s.asTable(loaded), target, 2)
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(name, "_G."), true
}

func (s *State) frameFuncValue(cf *callFrame) Value {
	if cf.kind == frameLua {
		if cl := s.frameClosure(cf); cl != nil {
			return ClosureValue(cl)
		}
		return NilValue()
	}
	if !cf.nativeFn.IsNil() {
		return cf.nativeFn
	}
	if cf.topProtected {
		return NilValue()
	}
	if cf.kind == framePCall {
		return s.GetGlobal("pcall")
	}
	if cf.kind == frameXPCall {
		return s.GetGlobal("xpcall")
	}
	return NilValue()
}

func (s *State) formatTracebackFrame(th *Thread, cfIdx int) string {
	frames := th.framesSlice(s.arena)
	cf := &frames[cfIdx]
	var (
		ss          string
		line        int
		what        string
		lineDefined int
		name        string
		namewhat    string
		fnVal       Value
		isTail      bool
	)
	if cf.kind != frameLua {
		ss = "[C]"
		line = -1
		what = "C"
		lineDefined = -1
		if !cf.topProtected {
			name, namewhat = s.funcNameFromCall(th, cfIdx)
			fnVal = s.frameFuncValue(cf)
		}
	} else {
		cl := s.frameClosure(cf)
		if cl == nil {
			return "\n\t[C]: in ?"
		}
		p := s.boundProtoOf(cl).proto
		pc := cf.pc
		if !cf.atCurrentPC && pc > 0 {
			pc--
		}
		line = getFuncLine(p, pc)
		src := p.Source
		if p.NoSource {
			src = "=?"
		}
		ss = shortSrc(src)
		lineDefined = p.LineDefined
		if p.LineDefined == 0 {
			what = "main"
		} else {
			what = "Lua"
		}
		name, namewhat = s.funcNameFromCall(th, cfIdx)
		fnVal = ClosureValue(cl)
		isTail = cf.isTailCall
	}
	var eb strings.Builder
	eb.WriteString("\n\t")
	eb.WriteString(ss)
	if line > 0 {
		eb.WriteString(fmt.Sprintf(":%d: in ", line))
	} else {
		eb.WriteString(": in ")
	}
	// Exact lauxlib.c:96-109 pushfuncname precedence:
	// namewhat != "" FIRST (even for main chunks!), then main chunk, then global name, then <src:line>, else "?".
	if namewhat != "" {
		eb.WriteString(fmt.Sprintf("%s '%s'", namewhat, name))
	} else if what == "main" {
		eb.WriteString("main chunk")
	} else if gname, ok := s.globalFuncName(fnVal); ok {
		eb.WriteString(fmt.Sprintf("function '%s'", gname))
	} else if what != "C" {
		eb.WriteString(fmt.Sprintf("function <%s:%d>", ss, lineDefined))
	} else {
		eb.WriteByte('?')
	}
	if isTail {
		eb.WriteString("\n\t(...tail calls...)")
	}
	return eb.String()
}

func (s *State) formatTracebackWithCancel(th *Thread, msg string, hasMsg bool, level int, _ string, cancelFn func() error) (string, error) {
	var sb strings.Builder
	if hasMsg {
		work := 0
		if err := writeStringWithCancel(&sb, msg, cancelFn, &work); err != nil {
			return "", err
		}
		sb.WriteByte('\n')
	}
	sb.WriteString("stack traceback:")
	if th == nil || level < 0 || th.nframe <= 0 {
		return sb.String(), nil
	}
	// Exact port of PUC-Rio lauxlib.c:131-158 luaL_traceback (including post-increment skip math, RC11).
	const (
		levels1 = 10
		levels2 = 11
	)
	last := th.nframe - 1
	limit2show := -1
	if last-level > levels1+levels2 {
		limit2show = levels1
	}
	lvl := level
	for lvl >= 0 && lvl < th.nframe {
		curLvl := lvl
		lvl++
		if limit2show == 0 {
			n := last - lvl - levels2 + 1
			sb.WriteString(fmt.Sprintf("\n\t...\t(skipping %d levels)", n))
			lvl += n
			limit2show = -1
		} else {
			if limit2show > 0 {
				limit2show--
			}
			cfIdx := th.nframe - 1 - curLvl
			sb.WriteString(s.formatTracebackFrame(th, cfIdx))
		}
	}
	return sb.String(), nil
}

func nativeDebugTraceback(s *State, args []Value) ([]Value, error) {
	th, argOff := optThreadArg(s, args)
	var msg string
	hasMsg := false
	msgVal := argAt(args, argOff+1)
	if !msgVal.IsNoneOrNil() {
		if msgVal.IsString() {
			msg = s.strOf(msgVal)
			hasMsg = true
		} else if msgVal.IsNumber() {
			msg = s.FormatValue(msgVal)
			hasMsg = true
		} else {
			return []Value{msgVal}, nil
		}
	}
	defLevel := int64(1)
	if th != s.cur() {
		defLevel = 0
	}
	lv, err := s.OptInt(args, argOff+2, defLevel)
	if err != nil {
		return nil, err
	}
	level := int(int32(lv))
	if hasMsg && s.memCtrl {
		if err := s.checkMem(int64(len(msg)) + 256); err != nil {
			return nil, err
		}
	}
	tb, err := s.formatTracebackWithCancel(th, msg, hasMsg, level, "", s.nativeCancelFunc())
	if err != nil {
		return nil, err
	}
	ls, err := s.TryIntern(tb)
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

func parseGetInfoWhat(what string, cancelFn func() error) (uint8, string, error) {
	var flags uint8
	for i := 0; i < len(what); i++ {
		if cancelFn != nil && i > 0 && (i&4095) == 0 {
			if err := cancelFn(); err != nil {
				return 0, "", err
			}
		}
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
			return 0, "invalid option", nil
		}
	}
	return flags, "", nil
}

func fillCFrameInfo(s *State, flags uint8, cfunc Value, cname, namewhat string, extraArgs, ftransfer, ntransfer int64) (*Table, error) {
	info, err := s.TryNewTable(0, 10)
	if err != nil {
		return nil, err
	}
	if s.memCtrl {
		ref := s.Ref(TableValue(info))
		defer s.Unref(ref)
	}
	nups := int64(s.nativeUpvalueCountVal(cfunc))
	if flags&infoFlagS != 0 {
		info.RawSetStr(s, s.intern.Intern("what"), StringValue(s.intern.Intern("C")))
		info.RawSetStr(s, s.intern.Intern("source"), StringValue(s.intern.Intern("=[C]")))
		info.RawSetStr(s, s.intern.Intern("short_src"), StringValue(s.intern.Intern("[C]")))
		info.RawSetStr(s, s.intern.Intern("linedefined"), IntValue(-1))
		info.RawSetStr(s, s.intern.Intern("lastlinedefined"), IntValue(-1))
	}
	if flags&infoFlagL != 0 {
		info.RawSetStr(s, s.intern.Intern("currentline"), IntValue(-1))
	}
	if flags&infoFlagN != 0 {
		if cname != "" || namewhat != "" {
			info.RawSetStr(s, s.intern.Intern("name"), StringValue(s.intern.Intern(cname)))
		}
		info.RawSetStr(s, s.intern.Intern("namewhat"), StringValue(s.intern.Intern(namewhat)))
	}
	if flags&infoFlagU != 0 {
		info.RawSetStr(s, s.intern.Intern("nups"), IntValue(nups))
		info.RawSetStr(s, s.intern.Intern("nparams"), IntValue(0))
		info.RawSetStr(s, s.intern.Intern("isvararg"), TrueValue())
	}
	if flags&infoFlagT != 0 {
		info.RawSetStr(s, s.intern.Intern("istailcall"), FalseValue())
		info.RawSetStr(s, s.intern.Intern("extraargs"), IntValue(extraArgs))
	}
	if flags&infoFlagR != 0 {
		info.RawSetStr(s, s.intern.Intern("ftransfer"), IntValue(ftransfer))
		info.RawSetStr(s, s.intern.Intern("ntransfer"), IntValue(ntransfer))
	}
	if flags&infoFlagF != 0 {
		info.RawSetStr(s, s.intern.Intern("func"), cfunc)
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
	}
	return info, nil
}

func nativeDebugGetInfo(s *State, args []Value) ([]Value, error) {
	th, argOff := optThreadArg(s, args)
	// Exact PUC-Rio ldblib.c:154-169 order:
	// 1) optstring(arg+2), 2) check options[0] != '>', 3) function or checkinteger(arg+1)+getstack,
	// 4) validate remaining option characters via lua_getinfo.
	options, err := s.OptString(args, argOff+2, "flnSrtu")
	if err != nil {
		return nil, err
	}
	options = CutAtNUL(options)
	if err := s.ArgCheck(len(options) == 0 || options[0] != '>', argOff+2, "invalid option '>'"); err != nil {
		return nil, err
	}

	var fn Value
	var cf *callFrame
	cfIdx := -1
	isCFrame := false
	arg1 := argAt(args, argOff+1)
	if arg1.IsFunction() {
		fn = arg1
	} else {
		lv, err := s.CheckInt(args, argOff+1)
		if err != nil {
			return nil, err
		}
		// PUC-Rio ldblib.c:163 casts luaL_checkinteger to int (32-bit), so math.mininteger -> 0 (RC23).
		lvl := int(int32(lv))
		if lvl < 0 || lvl >= th.nframe {
			return []Value{NilValue()}, nil
		}
		frames := th.framesSlice(s.arena)
		cfIdx = th.nframe - 1 - lvl
		cf = &frames[cfIdx]
		if cf.kind == frameLua {
			if cl := s.frameClosure(cf); cl != nil {
				fn = ClosureValue(cl)
			}
		} else {
			isCFrame = true
		}
	}

	var flags uint8
	if argAt(args, argOff+2).IsNoneOrNil() {
		flags = defaultGetInfoFlags
	} else {
		var badOpt string
		flags, badOpt, err = parseGetInfoWhat(options, s.nativeCancelFunc())
		if err != nil {
			return nil, err
		}
		if badOpt != "" {
			return nil, s.ArgError(argOff+2, badOpt)
		}
	}

	if isCFrame {
		cfunc := s.frameFuncValue(cf)
		cname, namewhat := "", ""
		if !cf.topProtected {
			cname, namewhat = s.funcNameFromCall(th, cfIdx)
		}
		info, err := fillCFrameInfo(s, flags, cfunc, cname, namewhat, int64(cf.extraArgs), int64(cf.ftransfer), int64(cf.ntransfer))
		if err != nil {
			return nil, err
		}
		return []Value{TableValue(info)}, nil
	}

	info, err := s.TryNewTable(0, 12)
	if err != nil {
		return nil, err
	}
	if s.memCtrl {
		infoRef := s.Ref(TableValue(info))
		defer s.Unref(infoRef)
	}
	if fn.isClosure() {
		p := s.boundProtoOf(s.asClosure(fn)).proto
		if flags&infoFlagS != 0 {
			src := p.Source
			if p.NoSource {
				src = "=?"
			}
			srcLS, serr := s.TryIntern(src)
			if serr != nil {
				return nil, serr
			}
			shortLS, serr := s.TryIntern(shortSrc(src))
			if serr != nil {
				return nil, serr
			}
			info.RawSetStr(s, s.intern.Intern("source"), StringValue(srcLS))
			info.RawSetStr(s, s.intern.Intern("short_src"), StringValue(shortLS))
			info.RawSetStr(s, s.intern.Intern("linedefined"), IntValue(int64(p.LineDefined)))
			info.RawSetStr(s, s.intern.Intern("lastlinedefined"), IntValue(int64(p.LastLineDefined)))
			w := "Lua"
			if p.LineDefined == 0 {
				w = "main"
			}
			info.RawSetStr(s, s.intern.Intern("what"), StringValue(s.intern.Intern(w)))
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
			info.RawSetStr(s, s.intern.Intern("currentline"), IntValue(int64(line)))
		}
		if flags&infoFlagU != 0 {
			info.RawSetStr(s, s.intern.Intern("nups"), IntValue(int64(len(p.Upvalues))))
			info.RawSetStr(s, s.intern.Intern("nparams"), IntValue(int64(p.NumParams)))
			info.RawSetStr(s, s.intern.Intern("isvararg"), BoolValue(p.IsVararg()))
		}
		if flags&infoFlagT != 0 {
			tc := false
			ea := int64(0)
			if cf != nil {
				tc = cf.isTailCall
				ea = int64(cf.extraArgs)
			}
			info.RawSetStr(s, s.intern.Intern("istailcall"), BoolValue(tc))
			info.RawSetStr(s, s.intern.Intern("extraargs"), IntValue(ea))
		}
		if flags&infoFlagN != 0 {
			name, namewhat := "", ""
			if cf != nil && cfIdx >= 0 {
				name, namewhat = s.funcNameFromCall(th, cfIdx)
			}
			if name != "" || namewhat != "" {
				nameLS, nerr := s.TryIntern(name)
				if nerr != nil {
					return nil, nerr
				}
				info.RawSetStr(s, s.intern.Intern("name"), StringValue(nameLS))
			}
			info.RawSetStr(s, s.intern.Intern("namewhat"), StringValue(s.intern.Intern(namewhat)))
		}
		if flags&infoFlagR != 0 {
			ft, nt := int64(0), int64(0)
			if cf != nil {
				ft = int64(cf.ftransfer)
				nt = int64(cf.ntransfer)
			}
			info.RawSetStr(s, s.intern.Intern("ftransfer"), IntValue(ft))
			info.RawSetStr(s, s.intern.Intern("ntransfer"), IntValue(nt))
		}
		if flags&infoFlagF != 0 {
			info.RawSetStr(s, s.intern.Intern("func"), fn)
		}
		if flags&infoFlagActL != 0 {
			al, err := s.TryNewTable(0, 16)
			if err != nil {
				return nil, err
			}
			info.RawSetStr(s, s.intern.Intern("activelines"), TableValue(al))
			if err := s.ConsumeMemErr(); err != nil {
				return nil, err
			}
			startPC := 0
			if len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP {
				startPC = 1
			}
			cancelFn := s.nativeCancelFunc()
			for pc := startPC; pc < len(p.LineInfo); pc++ {
				if cancelFn != nil && pc > startPC && ((pc-startPC)&1023) == 0 {
					if cerr := cancelFn(); cerr != nil {
						return nil, cerr
					}
				}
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
			info.RawSetStr(s, s.intern.Intern("source"), StringValue(s.intern.Intern("=[C]")))
			info.RawSetStr(s, s.intern.Intern("short_src"), StringValue(s.intern.Intern("[C]")))
			info.RawSetStr(s, s.intern.Intern("linedefined"), IntValue(-1))
			info.RawSetStr(s, s.intern.Intern("lastlinedefined"), IntValue(-1))
			info.RawSetStr(s, s.intern.Intern("what"), StringValue(s.intern.Intern("C")))
		}
		if flags&infoFlagL != 0 {
			info.RawSetStr(s, s.intern.Intern("currentline"), IntValue(-1))
		}
		if flags&infoFlagU != 0 {
			nups := int64(s.nativeUpvalueCountVal(fn))
			info.RawSetStr(s, s.intern.Intern("nups"), IntValue(nups))
			info.RawSetStr(s, s.intern.Intern("nparams"), IntValue(0))
			info.RawSetStr(s, s.intern.Intern("isvararg"), TrueValue())
		}
		if flags&infoFlagN != 0 {
			info.RawSetStr(s, s.intern.Intern("namewhat"), StringValue(s.intern.Intern("")))
		}
		if flags&infoFlagT != 0 {
			info.RawSetStr(s, s.intern.Intern("istailcall"), FalseValue())
			info.RawSetStr(s, s.intern.Intern("extraargs"), IntValue(0))
		}
		if flags&infoFlagR != 0 {
			info.RawSetStr(s, s.intern.Intern("ftransfer"), IntValue(0))
			info.RawSetStr(s, s.intern.Intern("ntransfer"), IntValue(0))
		}
		if flags&infoFlagF != 0 {
			info.RawSetStr(s, s.intern.Intern("func"), fn)
		}
	}
	if err := s.ConsumeMemErr(); err != nil {
		return nil, err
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
		bytecode.OP_FORLOOP, bytecode.OP_FORPREP, bytecode.OP_TFORPREP, bytecode.OP_TFORCALL, bytecode.OP_TFORLOOP,
		bytecode.OP_SETLIST, bytecode.OP_ERRNNIL, bytecode.OP_VARARGPREP, bytecode.OP_EXTRAARG:
		return false
	default:
		return true
	}
}

func isMMMode(op bytecode.OpCode) bool {
	return op == bytecode.OP_MMBIN || op == bytecode.OP_MMBINI || op == bytecode.OP_MMBINK
}

// findSetReg finds the last instruction before lastpc that set register reg (ldebug.c:443-486).
func findSetReg(p *bytecode.Proto, lastpc, reg int) int {
	setreg := -1
	jmptarget := 0
	if lastpc >= 0 && lastpc < len(p.Code) && isMMMode(p.Code[lastpc].Op()) {
		lastpc--
	}
	for pc := 0; pc < lastpc; pc++ {
		w := p.Code[pc]
		op := w.Op()
		a := int(w.A())
		sets := false
		switch op {
		case bytecode.OP_LOADNIL:
			b := int(w.B())
			sets = a <= reg && reg <= a+b
		case bytecode.OP_TFORCALL:
			sets = reg >= a+2
		case bytecode.OP_CALL, bytecode.OP_TAILCALL:
			sets = reg >= a
		case bytecode.OP_JMP:
			dest := pc + 1 + w.SJ()
			if dest <= lastpc && dest > jmptarget {
				jmptarget = dest
			}
		default:
			sets = opSetsA(op) && reg == a
		}
		if sets {
			if pc < jmptarget {
				setreg = -1
			} else {
				setreg = pc
			}
		}
	}
	return setreg
}

func kname(p *bytecode.Proto, idx int) (string, string) {
	if idx >= 0 && idx < len(p.Consts) && p.Consts[idx].Kind == bytecode.ConstString {
		return p.Consts[idx].Str, "constant"
	}
	return "?", ""
}

// resolveRegObjName ports PUC-Rio ldebug.c:505-533 (basicgetobjname) using idiomatic Go multi-return.
func resolveRegObjName(p *bytecode.Proto, reg, lastPC int) (name, kind string, setPC int) {
	if ln, ok := findLocalName(p, reg+1, lastPC); ok {
		return ln, "local", lastPC
	}
	pc := findSetReg(p, lastPC, reg)
	if pc < 0 {
		return "", "", -1
	}
	w := p.Code[pc]
	switch w.Op() {
	case bytecode.OP_MOVE:
		b := int(w.B())
		if b < int(w.A()) {
			return resolveRegObjName(p, b, pc)
		}
	case bytecode.OP_GETUPVAL:
		uvIdx := int(w.B())
		if uvIdx < len(p.Upvalues) {
			return upvalDiagName(p.Upvalues[uvIdx]), "upvalue", pc
		}
		return "?", "upvalue", pc
	case bytecode.OP_LOADK:
		n, k := kname(p, w.Bx())
		return n, k, pc
	case bytecode.OP_LOADKX:
		if pc+1 < len(p.Code) {
			n, k := kname(p, p.Code[pc+1].Ax())
			return n, k, pc
		}
	}
	return "", "", pc
}

func rname(p *bytecode.Proto, pc, c int) string {
	name, what, _ := resolveRegObjName(p, c, pc)
	if what != "constant" {
		return "?"
	}
	return name
}

func isEnvAccess(p *bytecode.Proto, pc int, w bytecode.Instruction, isUp bool) string {
	t := int(w.B())
	var name string
	var valid bool
	if isUp {
		if t < len(p.Upvalues) {
			name = upvalDiagName(p.Upvalues[t])
			valid = true
		}
	} else {
		n, what, _ := resolveRegObjName(p, t, pc)
		if what == "local" || what == "upvalue" {
			name = n
			valid = true
		}
	}
	if valid && name == "_ENV" {
		return "global"
	}
	return "field"
}

// findObjectName ports PUC-Rio ldebug.c:569-606 (getobjname).
func findObjectName(p *bytecode.Proto, reg, lastpc int) (string, string) {
	name, kind, setPC := resolveRegObjName(p, reg, lastpc)
	if kind != "" {
		return name, kind
	}
	if setPC < 0 {
		return "", ""
	}
	w := p.Code[setPC]
	switch w.Op() {
	case bytecode.OP_GETTABUP:
		n, _ := kname(p, int(w.C()))
		return n, isEnvAccess(p, setPC, w, true)
	case bytecode.OP_GETTABLE, bytecode.OP_GETVARG:
		return rname(p, setPC, int(w.C())), isEnvAccess(p, setPC, w, false)
	case bytecode.OP_GETI:
		return "integer index", "field"
	case bytecode.OP_GETFIELD:
		n, _ := kname(p, int(w.C()))
		return n, isEnvAccess(p, setPC, w, false)
	case bytecode.OP_SELF:
		n, _ := kname(p, int(w.C()))
		return n, "method"
	}
	return "", ""
}

func funcNameFromCode(p *bytecode.Proto, pc int) (string, string) {
	if p == nil || pc < 0 || pc >= len(p.Code) {
		return "", ""
	}
	w := p.Code[pc]
	switch w.Op() {
	case bytecode.OP_CALL, bytecode.OP_TAILCALL:
		return findObjectName(p, int(w.A()), pc)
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

func (s *State) funcNameFromCallerFrame(caller *callFrame) (string, string) {
	if caller == nil || caller.kind != frameLua {
		return "", ""
	}
	cl := s.frameClosure(caller)
	if cl == nil {
		return "", ""
	}
	return funcNameFromCode(s.boundProtoOf(cl).proto, caller.pc-1)
}

func (s *State) funcNameFromCall(th *Thread, cfIdx int) (string, string) {
	if cfIdx < 0 || cfIdx >= th.nframe {
		return "", ""
	}
	frames := th.framesSlice(s.arena)
	if frames[cfIdx].isHook {
		return "?", "hook"
	}
	if frames[cfIdx].isFinalizer {
		return "__gc", "metamethod"
	}
	if cfIdx == 0 || frames[cfIdx].isTailCall {
		return "", ""
	}
	callerIdx := cfIdx - 1
	if callerIdx < 0 || frames[callerIdx].kind != frameLua {
		return "", ""
	}
	return s.funcNameFromCallerFrame(&frames[callerIdx])
}

func frameLocalLimit(s *State, th *Thread, cfIdx int) int {
	frames := th.framesSlice(s.arena)
	cf := &frames[cfIdx]
	limit := int(s.boundProtoOf(s.frameClosure(cf)).maxStack)
	if cfIdx+1 < th.nframe {
		if nextLim := frames[cfIdx+1].funcIdx - cf.base; nextLim >= 0 && nextLim < limit {
			limit = nextLim
		}
	} else {
		if curLim := th.top - cf.base; curLim >= 0 && curLim < limit {
			limit = curLim
		}
	}
	if cf.ntransfer > 0 {
		if tLim := int(cf.ftransfer) + int(cf.ntransfer) - 1; tLim > limit {
			limit = tLim
		}
	}
	return limit
}

func nativeFrameLocalLimit(s *State, th *Thread, cfIdx int) int {
	frames := th.framesSlice(s.arena)
	cf := &frames[cfIdx]
	var lim int
	if cfIdx+1 < th.nframe {
		lim = frames[cfIdx+1].funcIdx - cf.base
	} else {
		lim = th.top - cf.base
	}
	if lim < 0 {
		lim = 0
	}
	if cf.ntransfer > 0 {
		if end := int(cf.ftransfer) + int(cf.ntransfer) - 1; end > lim {
			lim = end
		}
	}
	return lim
}

func nativeDebugGetLocal(s *State, args []Value) ([]Value, error) {
	th, argOff := optThreadArg(s, args)
	// Exact PUC-Rio ldblib.c:209-234 order: check nvar (#2) BEFORE checking function/level (#1).
	nvar64, err := s.CheckInt(args, argOff+2)
	if err != nil {
		return nil, err
	}
	nvar := int(int32(nvar64))
	if arg1 := argAt(args, argOff+1); arg1.IsFunction() {
		if name, ok := s.GetFuncParam(arg1, nvar); ok {
			return []Value{StringValue(s.intern.Intern(name))}, nil
		}
		return []Value{NilValue()}, nil
	}
	lvl64, err := s.CheckInt(args, argOff+1)
	if err != nil {
		return nil, err
	}
	level := int(int32(lvl64))
	if level < 0 || level >= th.nframe {
		return nil, s.ArgError(argOff+1, "level out of range")
	}
	name, val, ok := s.GetLocal(th, level, nvar)
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{StringValue(s.intern.Intern(name)), val}, nil
}

func nativeDebugSetLocal(s *State, args []Value) ([]Value, error) {
	th, argOff := optThreadArg(s, args)
	// Exact PUC-Rio ldblib.c:242-254 order: level (#1), nvar (#2), getstack, checkany (#3).
	lvl64, err := s.CheckInt(args, argOff+1)
	if err != nil {
		return nil, err
	}
	level := int(int32(lvl64))
	nvar64, err := s.CheckInt(args, argOff+2)
	if err != nil {
		return nil, err
	}
	nvar := int(int32(nvar64))
	if level < 0 || level >= th.nframe {
		return nil, s.ArgError(argOff+1, "level out of range")
	}
	if err := s.CheckAny(args, argOff+3); err != nil {
		return nil, err
	}
	name, ok := s.SetLocal(th, level, nvar, args[argOff+2])
	if !ok {
		return []Value{NilValue()}, nil
	}
	return []Value{StringValue(s.intern.Intern(name))}, nil
}

func nativeDebugGetUpvalue(s *State, args []Value) ([]Value, error) {
	// Exact PUC-Rio ldblib.c:263-264: checkinteger(2) before checktype(1, TFUNCTION).
	n64, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	idx := int(int32(n64))
	if err := s.CheckType(args, 1, TypeFunction); err != nil {
		return nil, err
	}
	if args[0].isNative() {
		n := s.nativeUpvalueCountVal(args[0])
		if idx >= 1 && idx <= n {
			val, _ := s.nativeUpvalGet(args[0], idx-1)
			return []Value{StringValue(s.intern.Intern("")), val}, nil
		}
		return nil, nil
	}
	cl := s.asClosure(args[0])
	if idx < 1 || idx > s.closureUpvalCount(cl) {
		return nil, nil
	}
	p := s.boundProtoOf(cl).proto
	name := "(no name)"
	if idx-1 < len(p.Upvalues) {
		ud := p.Upvalues[idx-1]
		if ud.Name != "" || ud.EmptyName {
			name = ud.Name
		}
	}
	uv := s.closureUpval(cl, idx-1)
	return []Value{StringValue(s.intern.Intern(name)), uv.Get(s)}, nil
}

func nativeDebugSetUpvalue(s *State, args []Value) ([]Value, error) {
	// Exact PUC-Rio ldblib.c:279,263-264: checkany(3), checkinteger(2), checktype(1, TFUNCTION).
	if err := s.CheckAny(args, 3); err != nil {
		return nil, err
	}
	n64, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	idx := int(int32(n64))
	if err := s.CheckType(args, 1, TypeFunction); err != nil {
		return nil, err
	}
	if args[0].isNative() {
		n := s.nativeUpvalueCountVal(args[0])
		if idx >= 1 && idx <= n {
			s.nativeUpvalSet(args[0], idx-1, args[2])
			return []Value{StringValue(s.intern.Intern(""))}, nil
		}
		return nil, nil
	}
	cl := s.asClosure(args[0])
	if idx < 1 || idx > s.closureUpvalCount(cl) {
		return nil, nil
	}
	uv := s.closureUpval(cl, idx-1)
	uv.Set(s, args[2])
	s.protoEpoch++
	p := s.boundProtoOf(cl).proto
	name := "(no name)"
	if idx-1 < len(p.Upvalues) {
		ud := p.Upvalues[idx-1]
		if ud.Name != "" || ud.EmptyName {
			name = ud.Name
		}
	}
	return []Value{StringValue(s.intern.Intern(name))}, nil
}

func nativeDebugUpvalueID(s *State, args []Value) ([]Value, error) {
	// Exact PUC-Rio ldblib.c:290-291: checkinteger(2) before checktype(1, TFUNCTION).
	n64, err := s.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	idx := int(int32(n64))
	if err := s.CheckType(args, 1, TypeFunction); err != nil {
		return nil, err
	}
	if args[0].isNative() {
		n := s.nativeUpvalueCountVal(args[0])
		if idx < 1 || idx > n {
			return []Value{NilValue()}, nil
		}
		tok, err := s.nativeUpvalID(args[0], idx-1)
		if err != nil {
			return nil, err
		}
		return []Value{LightUDTokenValue(tok)}, nil
	}
	cl := s.asClosure(args[0])
	if idx < 1 || idx > s.closureUpvalCount(cl) {
		return []Value{NilValue()}, nil
	}
	return []Value{LightUDTokenValue(s.closureUpval(cl, idx-1).tokenID(s))}, nil
}

func (s *State) checkUpvalJoinArg(args []Value, argf, argnup int) (int, error) {
	n64, err := s.CheckInt(args, argnup)
	if err != nil {
		return 0, err
	}
	nup := int(int32(n64))
	if err := s.CheckType(args, argf, TypeFunction); err != nil {
		return 0, err
	}
	fn := args[argf-1]
	var maxUp int
	if fn.isClosure() {
		maxUp = s.closureUpvalCount(s.asClosure(fn))
	} else {
		maxUp = s.nativeUpvalueCountVal(fn)
	}
	if err := s.ArgCheck(nup >= 1 && nup <= maxUp, argnup, "invalid upvalue index"); err != nil {
		return 0, err
	}
	return nup, nil
}

func nativeDebugUpvalueJoin(s *State, args []Value) ([]Value, error) {
	n1, err := s.checkUpvalJoinArg(args, 1, 2)
	if err != nil {
		return nil, err
	}
	n2, err := s.checkUpvalJoinArg(args, 3, 4)
	if err != nil {
		return nil, err
	}
	if err := s.ArgCheck(args[0].isClosure(), 1, "Lua function expected"); err != nil {
		return nil, err
	}
	if err := s.ArgCheck(args[2].isClosure(), 3, "Lua function expected"); err != nil {
		return nil, err
	}
	c1, c2 := s.asClosure(args[0]), s.asClosure(args[2])
	s.setClosureUpval(c1, n1-1, s.closureUpval(c2, n2-1))
	s.protoEpoch++
	return nil, nil
}

func nativeDebugGetMetatable(s *State, args []Value) ([]Value, error) {
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	mt := s.getMetatableOf(args[0])
	if mt == nil {
		return []Value{NilValue()}, nil
	}
	return []Value{TableValue(mt)}, nil
}

func nativeDebugSetMetatable(s *State, args []Value) ([]Value, error) {
	t := argAt(args, 2)
	if err := s.ArgExpected(t.IsNil() || t.IsTable(), args, 2, "nil or table"); err != nil {
		return nil, err
	}
	var mt *Table
	if t.IsTable() {
		mt = s.asTable(t)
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
	n64, err := s.OptInt(args, 2, 1)
	if err != nil {
		return nil, err
	}
	n := int(int32(n64))
	if len(args) == 0 || !args[0].IsUserdata() {
		return []Value{NilValue()}, nil
	}
	u := s.asUserdata(args[0])
	if n < 1 || n > s.userdataUValCount(u) {
		return []Value{NilValue()}, nil
	}
	return []Value{s.userdataUValGet(u, n-1), TrueValue()}, nil
}

func nativeDebugSetUserValue(s *State, args []Value) ([]Value, error) {
	// Exact PUC-Rio ldblib.c:79-85 order: #3 (optional int), #1 (full userdata), #2 (any value).
	n64, err := s.OptInt(args, 3, 1)
	if err != nil {
		return nil, err
	}
	n := int(int32(n64))
	if err := s.CheckType(args, 1, TypeUserdata); err != nil {
		return nil, err
	}
	if err := s.CheckAny(args, 2); err != nil {
		return nil, err
	}
	u := s.asUserdata(args[0])
	if n < 1 || n > s.userdataUValCount(u) {
		return []Value{NilValue()}, nil
	}
	s.SetUserdataUValue(u, n-1, args[1])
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
	th.hook = NilValue()
	s.clearHostHook(th)
	if fn == nil || mask == 0 {
		th.hookMask = 0
		th.baseHookCount = 0
		th.hookCount = 0
		return nil
	}
	th.hostHookRef = s.goRefs.Alloc(fn)
	th.hookMask = mask
	th.baseHookCount = count
	th.hookCount = count
	if !th.hookYielded {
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
	return nil
}

func nativeDebugSetHook(s *State, args []Value) ([]Value, error) {
	th, argOff := optThreadArg(s, args)
	pushHookTableSlot := func(ht *Table, topSlots int) {
		// Match PUC-Rio ldblib.c:382-394 leaving _HOOKKEY on top of sethook's stack
		// so return hook sees exact ftransfer = topSlots + 2 (RC12 hooks_rc12.lua).
		if cur := s.cur(); cur != nil && cur.nframe > 0 {
			if cf := &cur.framesSlice(s.arena)[cur.nframe-1]; cf.kind == frameNative {
				slot := cf.base + topSlots
				if cur.ensureStack(s, slot+2) == nil {
					if ht != nil {
						cur.stackSlice(s.arena)[slot] = TableValue(ht)
					} else {
						cur.stackSlice(s.arena)[slot] = NilValue()
					}
					cur.top = slot + 1
				}
			}
		}
	}
	fnArg := argAt(args, argOff+1)
	if fnArg.IsNoneOrNil() {
		ht, err := s.syncHookKey(th, NilValue())
		if err != nil {
			return nil, err
		}
		th.hook = NilValue()
		s.clearHostHook(th)
		th.hookMask = 0
		th.baseHookCount = 0
		th.hookCount = 0
		pushHookTableSlot(ht, argOff+1)
		return nil, nil
	}
	// Exact PUC-Rio ldblib.c:377-379 order: checkstring(arg+2), checktype(arg+1, TFUNCTION), optinteger(arg+3, 0).
	maskStr, err := s.CheckString(args, argOff+2)
	if err != nil {
		return nil, err
	}
	maskStr = CutAtNUL(maskStr)
	if err := s.CheckType(args, argOff+1, TypeFunction); err != nil {
		return nil, err
	}
	c64, err := s.OptInt(args, argOff+3, 0)
	if err != nil {
		return nil, err
	}
	var mask HookMask
	cancelFn := s.nativeCancelFunc()
	const allMask = HookMaskCall | HookMaskRet | HookMaskLine
	for i := range len(maskStr) {
		if cancelFn != nil && i > 0 && (i&4095) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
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
	if ic := int(int32(c64)); ic > 0 {
		count = ic
		mask |= HookMaskCount
	}
	// Match PUC-Rio ldblib.c:382-393: always update registry._HOOKKEY[th] before
	// calling lua_sethook, even when mask == 0 (which disables the active hook while
	// preserving the table entry).
	ht, err := s.syncHookKey(th, fnArg)
	if err != nil {
		return nil, err
	}
	s.clearHostHook(th)
	if mask == 0 {
		th.hook = NilValue()
		th.hookMask = 0
		th.baseHookCount = 0
		th.hookCount = 0
		pushHookTableSlot(ht, len(args))
		return nil, nil
	}
	// Mark Lua hookf active; registry._HOOKKEY[th] is the sole source of truth for the callback.
	th.hook = TrueValue()
	th.hookMask = mask
	th.baseHookCount = count
	th.hookCount = count
	if !th.hookYielded {
		idx := th.nframe - 1
		if th == s.cur() && s.topFrameIsNative(th, stdBuiltinDebugSetHook) {
			idx--
		}
		if idx >= 0 {
			cf := &th.framesSlice(s.arena)[idx]
			if cf.kind == frameLua && !cf.atCurrentPC && cf.pc > 0 {
				cf.dirty = true
				cf.oldPC = cf.pc - 1
			}
		}
	}
	pushHookTableSlot(ht, len(args))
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
		hookVal = StringValue(s.intern.Intern("external hook"))
	} else {
		hookVal = s.lookupLuaHook(th)
	}
	return []Value{hookVal, StringValue(s.intern.Intern(sb.String())), IntValue(int64(th.baseHookCount))}, nil
}

// nativeDebugDebug implements Lua 5.5 debug.debug() interactive prompt (ldblib.c:db_debug).
// Shares the State's io.stdin buffered reader so subsequent io.read/loadfile calls never lose
// buffered bytes.
func nativeDebugDebug(s *State, _ []Value) ([]Value, error) {
	var fallback *bufio.Reader
	readLine := func() (string, error) {
		if !s.stdinInput.IsNil() {
			return s.ReadStdinLine()
		}
		if fallback == nil {
			fallback = bufio.NewReader(os.Stdin)
		}
		return fallback.ReadString('\n')
	}
	for {
		if w := s.errOutput(); w != nil {
			_, _ = fmt.Fprint(w, "lua_debug> ")
		}
		line, rerr := readLine()
		if len(line) == 0 && rerr != nil {
			return nil, nil
		}
		if line == "cont\n" || line == "cont\r\n" || (rerr != nil && line == "cont") {
			return nil, nil
		}
		fn, err := s.LoadTextChunk([]byte(line), "=(debug command)")
		if err != nil {
			if w := s.errOutput(); w != nil {
				_, _ = fmt.Fprintf(w, "%s\n", s.FormatError(err))
			}
			continue
		}
		if _, errVal, ok, err := s.CallProtected(fn, NilValue()); err != nil {
			if w := s.errOutput(); w != nil {
				_, _ = fmt.Fprintf(w, "%s\n", s.FormatError(err))
			}
		} else if !ok {
			if w := s.errOutput(); w != nil {
				if sv, terr := s.ToStringMeta(errVal); terr == nil && sv.IsString() {
					_, _ = fmt.Fprintf(w, "%s\n", s.strOf(sv))
				} else {
					_, _ = fmt.Fprintf(w, "%s\n", s.FormatError(&LuaError{Val: errVal}))
				}
			}
		}
	}
}

// DebugInfo carries Lua 5.5 activation-record and function metadata (matching lua_Debug).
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

func (s *State) resolveDebugThread(th *Thread) *Thread {
	if th == nil {
		return s.cur()
	}
	return th
}

// HasStack reports whether th (or the active thread if nil) has an activation frame at 0-based level.
func (s *State) HasStack(th *Thread, level int) bool {
	th = s.resolveDebugThread(th)
	return th != nil && level >= 0 && level < th.nframe
}

// StackDepth returns the total number of live activation frames on th (or the active thread if nil).
func (s *State) StackDepth(th *Thread) int {
	th = s.resolveDebugThread(th)
	if th == nil {
		return 0
	}
	return th.nframe
}

// GetStackInfo inspects the activation frame at 0-based level on th (matching lua_getstack + lua_getinfo).
// Empty what selects all standard options ("nSlutrf").
func (s *State) GetStackInfo(th *Thread, level int, what string) (DebugInfo, bool, error) {
	th = s.resolveDebugThread(th)
	if th == nil || level < 0 || level >= th.nframe {
		return DebugInfo{}, false, nil
	}
	flags := defaultGetInfoFlags
	if what != "" {
		if what[0] == '>' {
			return DebugInfo{}, false, fmt.Errorf("invalid option '>'")
		}
		var badOpt string
		var err error
		flags, badOpt, err = parseGetInfoWhat(what, nil)
		if err != nil {
			return DebugInfo{}, false, err
		}
		if badOpt != "" {
			return DebugInfo{}, false, fmt.Errorf("%s", badOpt)
		}
	}
	cfIdx := th.nframe - 1 - level
	cf := &th.framesSlice(s.arena)[cfIdx]
	return s.fillDebugInfo(th, cf, cfIdx, s.frameFuncValue(cf), flags), true, nil
}

// GetFuncInfo inspects a Lua closure or native function value (matching lua_getinfo(">...", ar)).
// Empty what selects all standard options ("nSlutrf").
func (s *State) GetFuncInfo(fn Value, what string) (DebugInfo, error) {
	if !fn.IsFunction() {
		return DebugInfo{}, fmt.Errorf("function expected, got %s", s.objTypeName(fn))
	}
	flags := defaultGetInfoFlags
	if what != "" {
		if what[0] == '>' {
			return DebugInfo{}, fmt.Errorf("invalid option '>'")
		}
		var badOpt string
		var err error
		flags, badOpt, err = parseGetInfoWhat(what, nil)
		if err != nil {
			return DebugInfo{}, err
		}
		if badOpt != "" {
			return DebugInfo{}, fmt.Errorf("%s", badOpt)
		}
	}
	return s.fillDebugInfo(nil, nil, -1, fn, flags), nil
}

func (s *State) fillDebugInfo(th *Thread, cf *callFrame, cfIdx int, fn Value, flags uint8) DebugInfo {
	var di DebugInfo
	if cf != nil && cf.kind != frameLua {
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
		if flags&infoFlagN != 0 && !cf.topProtected {
			di.Name, di.NameWhat = s.funcNameFromCall(th, cfIdx)
		}
		if flags&infoFlagU != 0 {
			di.NUps = s.nativeUpvalueCountVal(fn)
			di.IsVararg = true
		}
		if flags&infoFlagT != 0 {
			di.ExtraArgs = int(cf.extraArgs)
		}
		if flags&infoFlagR != 0 {
			di.FTransfer = int(cf.ftransfer)
			di.NTransfer = int(cf.ntransfer)
		}
		if flags&infoFlagF != 0 {
			di.Func = fn
		}
		return di
	}
	if fn.isClosure() {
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
		if flags&infoFlagN != 0 && cf != nil && cfIdx >= 0 {
			di.Name, di.NameWhat = s.funcNameFromCall(th, cfIdx)
		}
		if flags&infoFlagR != 0 && cf != nil {
			di.FTransfer = int(cf.ftransfer)
			di.NTransfer = int(cf.ntransfer)
		}
		if flags&infoFlagF != 0 {
			di.Func = fn
		}
		if flags&infoFlagActL != 0 {
			startPC := 0
			if len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP {
				startPC = 1
			}
			seen := make(map[int]struct{}, len(p.LineInfo))
			for pc := startPC; pc < len(p.LineInfo); pc++ {
				if ln := getFuncLine(p, pc); ln > 0 {
					if _, dup := seen[ln]; !dup {
						seen[ln] = struct{}{}
						di.ActiveLines = append(di.ActiveLines, ln)
					}
				}
			}
		}
		return di
	}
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
		di.NUps = s.nativeUpvalueCountVal(fn)
		di.IsVararg = true
	}
	if flags&infoFlagF != 0 {
		di.Func = fn
	}
	return di
}

// GetFuncParam returns the 1-based parameter name of a Lua closure (matching lua_getlocal(L, NULL, index)).
func (s *State) GetFuncParam(fn Value, index int) (string, bool) {
	if !fn.isClosure() {
		return "", false
	}
	p := s.boundProtoOf(s.asClosure(fn)).proto
	if index < 1 || index > int(p.NumParams) {
		return "", false
	}
	return findLocalName(p, index, 0)
}

// GetLocal reads local or negative vararg slot index at 0-based stack level on th (matching lua_getlocal).
func (s *State) GetLocal(th *Thread, level, index int) (string, Value, bool) {
	th = s.resolveDebugThread(th)
	if th == nil || level < 0 || level >= th.nframe || index == 0 {
		return "", NilValue(), false
	}
	cfIdx := th.nframe - 1 - level
	cf := &th.framesSlice(s.arena)[cfIdx]
	stack := th.stackSlice(s.arena)
	if cf.kind != frameLua {
		lim := nativeFrameLocalLimit(s, th, cfIdx)
		if index < 1 || index > lim || cf.base+index-1 >= len(stack) {
			return "", NilValue(), false
		}
		return "(C temporary)", stack[cf.base+index-1], true
	}
	cl := s.frameClosure(cf)
	if cl == nil {
		return "", NilValue(), false
	}
	p := s.boundProtoOf(cl).proto
	if index < 0 {
		if p.Flag&bytecode.PFVarargHidden == 0 || index == math.MinInt {
			return "", NilValue(), false
		}
		vi := -index
		if vi >= 1 && vi <= cf.nextraargs && cf.base-cf.nextraargs+vi-1 >= 0 {
			return "(vararg)", stack[cf.base-cf.nextraargs+vi-1], true
		}
		return "", NilValue(), false
	}
	limit := frameLocalLimit(s, th, cfIdx)
	if index > limit {
		return "", NilValue(), false
	}
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	name := "(temporary)"
	if ln, ok := findLocalName(p, index, pc); ok {
		name = ln
	}
	return name, th.localSlotValue(s, cf.base+index-1), true
}

// SetLocal writes local or negative vararg slot index at 0-based stack level on th (matching lua_setlocal).
func (s *State) SetLocal(th *Thread, level, index int, val Value) (string, bool) {
	th = s.resolveDebugThread(th)
	if th == nil || level < 0 || level >= th.nframe || index == 0 {
		return "", false
	}
	cfIdx := th.nframe - 1 - level
	cf := &th.framesSlice(s.arena)[cfIdx]
	stack := th.stackSlice(s.arena)
	if cf.kind != frameLua {
		lim := nativeFrameLocalLimit(s, th, cfIdx)
		if index < 1 || index > lim || cf.base+index-1 >= len(stack) {
			return "", false
		}
		stack[cf.base+index-1] = val
		return "(C temporary)", true
	}
	cl := s.frameClosure(cf)
	if cl == nil {
		return "", false
	}
	p := s.boundProtoOf(cl).proto
	if index < 0 {
		if p.Flag&bytecode.PFVarargHidden == 0 || index == math.MinInt {
			return "", false
		}
		vi := -index
		if vi >= 1 && vi <= cf.nextraargs && cf.base-cf.nextraargs+vi-1 >= 0 {
			stack[cf.base-cf.nextraargs+vi-1] = val
			return "(vararg)", true
		}
		return "", false
	}
	limit := frameLocalLimit(s, th, cfIdx)
	if index > limit {
		return "", false
	}
	th.setLocalSlotValue(s, cf.base+index-1, val)
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	if ln, ok := findLocalName(p, index, pc); ok {
		return ln, true
	}
	return "(temporary)", true
}

// GetUpvalue reads the 1-based upvalue of a Lua closure or C closure (matching lua_getupvalue).
func (s *State) GetUpvalue(fn Value, index int) (string, Value, bool) {
	if !fn.IsFunction() || index < 1 {
		return "", NilValue(), false
	}
	if fn.isNative() {
		if index > s.nativeUpvalueCountVal(fn) {
			return "", NilValue(), false
		}
		val, _ := s.nativeUpvalGet(fn, index-1)
		return "", val, true
	}
	cl := s.asClosure(fn)
	if index > s.closureUpvalCount(cl) {
		return "", NilValue(), false
	}
	p := s.boundProtoOf(cl).proto
	name := "(no name)"
	if index-1 < len(p.Upvalues) {
		ud := p.Upvalues[index-1]
		if ud.Name != "" || ud.EmptyName {
			name = ud.Name
		}
	}
	return name, s.closureUpval(cl, index-1).Get(s), true
}

// SetUpvalue writes the 1-based upvalue of a Lua closure or C closure (matching lua_setupvalue).
func (s *State) SetUpvalue(fn Value, index int, val Value) (string, bool) {
	if !fn.IsFunction() || index < 1 {
		return "", false
	}
	if fn.isNative() {
		if index > s.nativeUpvalueCountVal(fn) {
			return "", false
		}
		s.nativeUpvalSet(fn, index-1, val)
		return "", true
	}
	cl := s.asClosure(fn)
	if index > s.closureUpvalCount(cl) {
		return "", false
	}
	s.closureUpval(cl, index-1).Set(s, val)
	s.protoEpoch++
	p := s.boundProtoOf(cl).proto
	name := "(no name)"
	if index-1 < len(p.Upvalues) {
		ud := p.Upvalues[index-1]
		if ud.Name != "" || ud.EmptyName {
			name = ud.Name
		}
	}
	return name, true
}

// UpvalueID returns the unique identity token for the 1-based upvalue of fn (matching lua_upvalueid).
func (s *State) UpvalueID(fn Value, index int) (uint64, bool, error) {
	if !fn.IsFunction() || index < 1 {
		return 0, false, nil
	}
	if fn.isNative() {
		if index > s.nativeUpvalueCountVal(fn) {
			return 0, false, nil
		}
		tok, err := s.nativeUpvalID(fn, index-1)
		return tok, err == nil, err
	}
	cl := s.asClosure(fn)
	if index > s.closureUpvalCount(cl) {
		return 0, false, nil
	}
	return s.closureUpval(cl, index-1).tokenID(s), true, nil
}

// UpvalueJoin makes the idx1-th upvalue of Lua closure fn1 refer to the idx2-th upvalue of fn2
// (matching lua_upvaluejoin, maintaining GC write barriers and IC epoch invalidation).
func (s *State) UpvalueJoin(fn1 Value, idx1 int, fn2 Value, idx2 int) error {
	if !fn1.isClosure() {
		return fmt.Errorf("Lua function expected for target closure")
	}
	if !fn2.isClosure() {
		return fmt.Errorf("Lua function expected for source closure")
	}
	c1, c2 := s.asClosure(fn1), s.asClosure(fn2)
	if idx1 < 1 || idx1 > s.closureUpvalCount(c1) {
		return fmt.Errorf("invalid target upvalue index %d", idx1)
	}
	if idx2 < 1 || idx2 > s.closureUpvalCount(c2) {
		return fmt.Errorf("invalid source upvalue index %d", idx2)
	}
	s.setClosureUpval(c1, idx1-1, s.closureUpval(c2, idx2-1))
	s.protoEpoch++
	return nil
}

// GetHostHook returns the active Go-level host hook, mask, and base count on th (or active thread if nil).
func (s *State) GetHostHook(th *Thread) (HostHookFunc, HookMask, int) {
	th = s.resolveDebugThread(th)
	if th == nil || th.hostHookRef == arena.NullGoHandle {
		return nil, 0, 0
	}
	fn, _ := s.goRefs.GetAs[HostHookFunc](th.hostHookRef)
	return fn, th.hookMask, th.baseHookCount
}
