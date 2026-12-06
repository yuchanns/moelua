package moelua

import (
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/vm"
)

// WarnFunc receives Lua 5.5 warning messages emitted via warn() or State.Warning
// (matching PUC-Rio lua_WarnFunction / lua_setwarnf).
type WarnFunc func(msg string, toCont bool)

// WithWarnFunc installs a custom Lua 5.5 warning callback when constructing a State
// (matching lua_setwarnf).
func WithWarnFunc(fn WarnFunc) Option {
	return func(c *stateConfig) {
		c.warnFunc = fn
		c.hasWarn = true
	}
}

// SetWarnFunc installs or clears (when fn == nil) the Lua 5.5 warning callback on s
// (matching PUC-Rio lua_setwarnf).
func (s *State) SetWarnFunc(fn WarnFunc) {
	s.vm.SetWarnHook(fn)
}

// Warning emits a Lua 5.5 warning message through the State's active warning function
// (matching PUC-Rio lua_warning). When toCont is true, subsequent calls continue the
// same warning message.
func (s *State) Warning(msg string, toCont bool) {
	s.vm.DispatchWarning(msg, toCont)
}

// GCModeKind selects the Lua 5.5 garbage collector scheduling mode.
type GCModeKind int

const (
	GCModeIncremental  GCModeKind = 0
	GCModeGenerational GCModeKind = 1
)

// GCParamKind identifies a Lua 5.5 GC tuning parameter (lua.h: LUA_GCP*).
type GCParamKind int

const (
	GCParamMinorMul   GCParamKind = arena.ParamMinorMul
	GCParamMajorMinor GCParamKind = arena.ParamMajorMinor
	GCParamMinorMajor GCParamKind = arena.ParamMinorMajor
	GCParamPause      GCParamKind = arena.ParamPause
	GCParamStepMul    GCParamKind = arena.ParamStepMul
	GCParamStepSize   GCParamKind = arena.ParamStepSize
)

// GCCollect triggers a full garbage collection cycle (matching lua_gc(L, LUA_GCCOLLECT)).
func (s *State) GCCollect() {
	s.vm.GCControl(vm.GCCollect, 0, 0)
}

// GCStop pauses automatic garbage collection (matching lua_gc(L, LUA_GCSTOP)).
func (s *State) GCStop() {
	s.vm.GCControl(vm.GCStop, 0, 0)
}

// GCRestart resumes automatic garbage collection (matching lua_gc(L, LUA_GCRESTART)).
func (s *State) GCRestart() {
	s.vm.GCControl(vm.GCRestart, 0, 0)
}

// GCCount returns the Lua memory usage split into whole KiB and remainder bytes (0..1023),
// matching lua_gc(L, LUA_GCCOUNT) and lua_gc(L, LUA_GCCOUNTB).
func (s *State) GCCount() (kb int, remBytes int) {
	return s.vm.GCControl(vm.GCCount, 0, 0), s.vm.GCControl(vm.GCCountB, 0, 0)
}

// GCStep performs an incremental GC step proportional to bytes and reports whether a full cycle
// completed (matching lua_gc(L, LUA_GCSTEP, bytes)).
func (s *State) GCStep(bytes int) bool {
	return s.vm.GCControl(vm.GCStep, int64(bytes), 0) != 0
}

// GCIsRunning reports whether automatic garbage collection is currently enabled
// (matching lua_gc(L, LUA_GCISRUNNING)).
func (s *State) GCIsRunning() bool {
	return s.vm.GCControl(vm.GCIsRunning, 0, 0) != 0
}

// GCMode returns the current garbage collector mode (GCModeIncremental or GCModeGenerational).
func (s *State) GCMode() GCModeKind {
	if s.vm.GCMode() == vm.GCGen {
		return GCModeGenerational
	}
	return GCModeIncremental
}

// SetGCMode switches the garbage collector to mode and returns the previous mode
// (matching lua_gc(L, LUA_GCINC) / lua_gc(L, LUA_GCGEN)).
func (s *State) SetGCMode(mode GCModeKind) GCModeKind {
	prev := s.GCMode()
	switch mode {
	case GCModeGenerational:
		s.vm.GCControl(vm.GCGen, 0, 0)
	default:
		s.vm.GCControl(vm.GCInc, 0, 0)
	}
	return prev
}

// GCParam reads Lua 5.5 GC tuning parameter p without modifying it
// (matching lua_gc(L, LUA_GCPARAM, p, -1)).
func (s *State) GCParam(p GCParamKind) int {
	return s.vm.GCControl(vm.GCParam, int64(p), -1)
}

// SetGCParam updates Lua 5.5 GC tuning parameter p to val and returns its previous value
// (matching lua_gc(L, LUA_GCPARAM, p, val)).
func (s *State) SetGCParam(p GCParamKind, val int) int {
	return s.vm.GCControl(vm.GCParam, int64(p), val)
}

// ClearHostHook removes any active host debug hook on the current thread.
func (s *State) ClearHostHook() {
	s.SetHostHook(nil, 0, 0)
}

// ClearHostHook removes any active host debug hook on th.
func (th *Thread) ClearHostHook() {
	th.SetHostHook(nil, 0, 0)
}

// HostHook returns the active host debug hook, mask, and count on the current thread
// (matching lua_gethook / lua_gethookmask / lua_gethookcount).
func (s *State) HostHook() (HostHookFunc, HookMask, int) {
	orig, mask, count := s.vm.HostHookInfo(nil)
	fn, _ := orig.(HostHookFunc)
	return fn, mask, count
}

// HostHook returns the active host debug hook, mask, and count on th.
func (th *Thread) HostHook() (HostHookFunc, HookMask, int) {
	orig, mask, count := th.state.vm.HostHookInfo(th.raw)
	fn, _ := orig.(HostHookFunc)
	return fn, mask, count
}

// DebugInfo mirrors PUC-Rio Lua 5.5.1 lua_Debug populated by GetStackInfo / GetFuncInfo.
type DebugInfo struct {
	Event           HookEvent
	Name            string
	NameWhat        string
	What            string
	Source          string
	ShortSrc        string
	CurrentLine     int
	LineDefined     int
	LastLineDefined int
	NUps            int
	NParams         int
	IsVararg        bool
	IsTailCall      bool
	ExtraArgs       int
	FirstTransfer   int
	NumTransfer     int
	ActiveLines     []int
	ValidLines      *Table
	Func            Value
}

func parseWhatFlags(what string, allowFuncPrefix bool) (n, sFlag, l, u, t, r, f, L, ok bool) {
	if what == "" {
		return true, true, true, true, true, true, false, false, true
	}
	start := 0
	if what[0] == '>' {
		if !allowFuncPrefix {
			return false, false, false, false, false, false, false, false, false
		}
		start = 1
	}
	for i := start; i < len(what); i++ {
		switch what[i] {
		case 'n':
			n = true
		case 'S':
			sFlag = true
		case 'l':
			l = true
		case 'u':
			u = true
		case 't':
			t = true
		case 'r':
			r = true
		case 'f':
			f = true
		case 'L':
			L = true
		default:
			return false, false, false, false, false, false, false, false, false
		}
	}
	return n, sFlag, l, u, t, r, f, L, true
}

func (s *State) buildDebugInfo(raw vm.DebugInfo, what string, allowFuncPrefix bool) (*DebugInfo, bool) {
	nFlag, sFlag, lFlag, uFlag, tFlag, rFlag, fFlag, LFlag, ok := parseWhatFlags(what, allowFuncPrefix)
	if !ok {
		return nil, false
	}
	out := &DebugInfo{
		Event:       raw.Event,
		CurrentLine: -1,
	}
	if nFlag {
		out.Name = raw.Name
		out.NameWhat = raw.NameWhat
	}
	if sFlag {
		out.What = raw.What
		out.Source = raw.Source
		out.ShortSrc = raw.ShortSrc
		out.LineDefined = raw.LineDefined
		out.LastLineDefined = raw.LastLineDefined
	}
	if lFlag {
		out.CurrentLine = raw.CurrentLine
	}
	if uFlag {
		out.NUps = int(raw.Nups)
		out.NParams = int(raw.Nparams)
		out.IsVararg = raw.IsVararg
	}
	if tFlag {
		out.IsTailCall = raw.IsTailCall
		out.ExtraArgs = int(raw.ExtraArgs)
	}
	if rFlag {
		out.FirstTransfer = raw.FTransfer
		out.NumTransfer = raw.NTransfer
	}
	if fFlag {
		out.Func = raw.Func
	}
	if LFlag && raw.ActiveLines != nil {
		out.ValidLines = &Table{state: s, raw: raw.ActiveLines}
		out.ActiveLines = raw.ActiveLineNums
	}
	return out, true
}

// HasStack reports whether the active thread has a call frame at 0-based level (lua_getstack).
func (s *State) HasStack(level int) bool {
	return s.vm.HasStackLevel(nil, level)
}

// StackDepth returns the current call-frame depth on the active thread.
func (s *State) StackDepth() int {
	return s.vm.StackDepth(nil)
}

// GetStackInfo inspects the call frame at 0-based level according to what
// ("n", "S", "l", "u", "t", "r", "f", "L"), matching PUC-Rio lua_getstack + lua_getinfo.
func (s *State) GetStackInfo(level int, what string) (*DebugInfo, bool) {
	_, _, _, _, _, _, _, needL, ok := parseWhatFlags(what, false)
	if !ok {
		return nil, false
	}
	frameIdx := s.vm.FrameIndexAtLevel(nil, level)
	if frameIdx < 0 {
		return nil, false
	}
	raw, found, err := s.vm.GetDebugInfo(nil, frameIdx, Nil(), false, needL)
	if err != nil || !found {
		return nil, false
	}
	return s.buildDebugInfo(raw, what, false)
}

// GetFuncInfo inspects function Value fn according to what (matching lua_getinfo with ">...").
func (s *State) GetFuncInfo(fn Value, what string) (*DebugInfo, bool) {
	if !fn.IsFunction() {
		return nil, false
	}
	_, _, _, _, _, _, _, needL, ok := parseWhatFlags(what, true)
	if !ok {
		return nil, false
	}
	raw, found, err := s.vm.GetDebugInfo(nil, -1, fn, true, needL)
	if err != nil || !found {
		return nil, false
	}
	return s.buildDebugInfo(raw, what, true)
}

// GetLocal reads local variable n (1-based; negative indices read hidden varargs) at 0-based
// stack level (matching PUC-Rio lua_getlocal).
func (s *State) GetLocal(level, n int) (string, Value, bool) {
	frameIdx := s.vm.FrameIndexAtLevel(nil, level)
	if frameIdx < 0 {
		return "", Nil(), false
	}
	return s.vm.GetLocal(nil, frameIdx, n)
}

// GetFuncParam returns the 1-based parameter name of Lua function fn (matching lua_getlocal(L, NULL, n)).
func (s *State) GetFuncParam(fn Value, n int) (string, bool) {
	return s.vm.GetFuncParamName(fn, n)
}

// SetLocal writes val to local variable n (1-based; negative indices write hidden varargs) at
// 0-based stack level with proper upvalue synchronization (matching PUC-Rio lua_setlocal).
func (s *State) SetLocal(level, n int, val Value) (string, bool) {
	frameIdx := s.vm.FrameIndexAtLevel(nil, level)
	if frameIdx < 0 {
		return "", false
	}
	return s.vm.SetLocal(nil, frameIdx, n, val)
}

// GetUpvalue reads 1-based upvalue n of Lua or Go closure fn (matching PUC-Rio lua_getupvalue).
func (s *State) GetUpvalue(fn Value, n int) (string, Value, bool) {
	return s.vm.GetUpvalue(fn, n)
}

// SetUpvalue writes val to 1-based upvalue n of Lua or Go closure fn with a GC write barrier
// (matching PUC-Rio lua_setupvalue).
func (s *State) SetUpvalue(fn Value, n int, val Value) (string, bool) {
	return s.vm.SetUpvalue(fn, n, val)
}

// UpvalueID returns a unique stable identifier for 1-based upvalue n of Lua closure fn
// (matching PUC-Rio lua_upvalueid).
func (s *State) UpvalueID(fn Value, n int) (uintptr, bool) {
	id := s.vm.UpvalueID(fn, n)
	if id == 0 {
		return 0, false
	}
	return uintptr(id), true
}

// UpvalueJoin makes 1-based upvalue n1 of Lua closure fn1 share the same upvalue cell as
// 1-based upvalue n2 of Lua closure fn2 with GC write barrier (matching PUC-Rio lua_upvaluejoin).
func (s *State) UpvalueJoin(fn1 Value, n1 int, fn2 Value, n2 int) bool {
	return s.vm.UpvalueJoin(fn1, n1, fn2, n2) == nil
}
