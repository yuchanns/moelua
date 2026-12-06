package moelua

import (
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/vm"
)

// WarnFunc receives Lua warning fragments emitted by Lua warn(), __gc finalizer errors,
// and host Warning() calls (matching PUC-Rio lua_WarnFunction).
type WarnFunc func(msg string, toCont bool)

// WithWarnFunc installs a warning handler on the created State.
func WithWarnFunc(fn WarnFunc) Option {
	return func(c *stateConfig) {
		c.warnFunc = fn
		c.hasWarn = true
	}
}

// SetWarnFunc installs or clears (when fn == nil) the warning handler on s (lua_setwarnf).
func (s *State) SetWarnFunc(fn WarnFunc) {
	if !s.ready() {
		return
	}
	s.vm.SetWarnHook(fn)
}

// Warning emits a Lua warning message fragment (matching PUC-Rio lua_warning).
// When toCont is true, subsequent calls append to the same warning until a call with toCont == false.
func (s *State) Warning(msg string, toCont bool) {
	if !s.ready() {
		return
	}
	s.vm.DispatchWarning(msg, toCont)
}

// GCModeKind selects the active Lua 5.5.1 garbage collection strategy.
type GCModeKind int

const (
	GCModeIncremental  GCModeKind = 0
	GCModeGenerational GCModeKind = 1
)

// GCParamKind identifies one of the six Lua 5.5.1 GC tuning parameters (lua.h: LUA_GCP*).
type GCParamKind int

const (
	GCParamMinorMul   GCParamKind = arena.ParamMinorMul
	GCParamMajorMinor GCParamKind = arena.ParamMajorMinor
	GCParamMinorMajor GCParamKind = arena.ParamMinorMajor
	GCParamPause      GCParamKind = arena.ParamPause
	GCParamStepMul    GCParamKind = arena.ParamStepMul
	GCParamStepSize   GCParamKind = arena.ParamStepSize
)

// GCCollect performs a full Lua 5.5.1 garbage collection cycle (matching lua_gc LUA_GCCOLLECT).
func (s *State) GCCollect() {
	if s.ready() {
		s.vm.GCControl(vm.GCCollect, 0, 0)
	}
}

// GCStop stops automatic garbage collection (matching lua_gc LUA_GCSTOP).
func (s *State) GCStop() {
	if s.ready() {
		s.vm.GCControl(vm.GCStop, 0, 0)
	}
}

// GCRestart restarts automatic garbage collection (matching lua_gc LUA_GCRESTART).
func (s *State) GCRestart() {
	if s.ready() {
		s.vm.GCControl(vm.GCRestart, 0, 0)
	}
}

// GCCount returns the current VM-accounted memory usage split into whole KiB and remainder bytes
// (matching lua_gc LUA_GCCOUNT + LUA_GCCOUNTB).
func (s *State) GCCount() (kb int, remBytes int) {
	if !s.ready() {
		return 0, 0
	}
	return s.vm.GCControl(vm.GCCount, 0, 0), s.vm.GCControl(vm.GCCountB, 0, 0)
}

// GCStep performs an incremental garbage collection step of bytes (0 = default basic step),
// returning true if the step finished a collection cycle (matching lua_gc LUA_GCSTEP).
func (s *State) GCStep(bytes int) bool {
	if !s.ready() {
		return false
	}
	return s.vm.GCControl(vm.GCStep, int64(bytes), 0) != 0
}

// GCIsRunning reports whether automatic garbage collection is currently enabled (LUA_GCISRUNNING).
func (s *State) GCIsRunning() bool {
	if !s.ready() {
		return false
	}
	return s.vm.GCControl(vm.GCIsRunning, 0, 0) != 0
}

// GCMode returns the active garbage collector mode without modifying it.
func (s *State) GCMode() GCModeKind {
	if !s.ready() {
		return GCModeIncremental
	}
	if s.vm.GCMode() == vm.GCGen {
		return GCModeGenerational
	}
	return GCModeIncremental
}

// SetGCMode switches the collector to mode and returns the previous mode (LUA_GCINC / LUA_GCGEN).
func (s *State) SetGCMode(mode GCModeKind) GCModeKind {
	if !s.ready() {
		return GCModeIncremental
	}
	var prev int
	if mode == GCModeGenerational {
		prev = s.vm.GCControl(vm.GCGen, 0, 0)
	} else {
		prev = s.vm.GCControl(vm.GCInc, 0, 0)
	}
	if prev == vm.GCGen {
		return GCModeGenerational
	}
	return GCModeIncremental
}

// GCParam queries the current value of Lua 5.5 GC tuning parameter p (matching lua_gc LUA_GCPARAM with -1).
func (s *State) GCParam(p GCParamKind) int {
	if !s.ready() {
		return -1
	}
	return s.vm.GCControl(vm.GCParam, int64(p), -1)
}

// SetGCParam updates Lua 5.5 GC tuning parameter p to val and returns its previous value.
func (s *State) SetGCParam(p GCParamKind, val int) int {
	if !s.ready() {
		return -1
	}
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
	if !s.ready() {
		return nil, 0, 0
	}
	orig, mask, count := s.vm.HostHookInfo(nil)
	fn, _ := orig.(HostHookFunc)
	return fn, mask, count
}

// HostHook returns the active host debug hook, mask, and count on th.
func (th *Thread) HostHook() (HostHookFunc, HookMask, int) {
	if !th.ready() {
		return nil, 0, 0
	}
	orig, mask, count := th.state.vm.HostHookInfo(th.raw)
	fn, _ := orig.(HostHookFunc)
	return fn, mask, count
}

// HookMask returns the active debug hook mask on the current thread (lua_gethookmask).
func (s *State) HookMask() HookMask {
	_, mask, _ := s.HostHook()
	return mask
}

// HookCount returns the configured debug hook instruction count on the current thread (lua_gethookcount).
func (s *State) HookCount() int {
	_, _, count := s.HostHook()
	return count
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

func parseWhatFlags(what string) (n, sFlag, l, u, t, r, f, L, ok bool) {
	if what == "" {
		return true, true, true, true, true, true, false, false, true
	}
	for i := range len(what) {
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
		case '>':
			// accepted prefix in Lua C API for function queries
		default:
			return false, false, false, false, false, false, false, false, false
		}
	}
	return n, sFlag, l, u, t, r, f, L, true
}

func (s *State) buildDebugInfo(raw vm.DebugInfo, what string) (*DebugInfo, bool) {
	nFlag, sFlag, lFlag, uFlag, tFlag, rFlag, fFlag, LFlag, ok := parseWhatFlags(what)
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
	if !s.ready() {
		return false
	}
	return s.vm.HasStackLevel(nil, level)
}

// StackDepth returns the current call-frame depth on the active thread.
func (s *State) StackDepth() int {
	if !s.ready() {
		return 0
	}
	return s.vm.StackDepth(nil)
}

// GetStackInfo inspects the call frame at 0-based level according to what
// ("n", "S", "l", "u", "t", "r", "f", "L"), matching PUC-Rio lua_getstack + lua_getinfo.
func (s *State) GetStackInfo(level int, what string) (*DebugInfo, bool) {
	if !s.ready() {
		return nil, false
	}
	_, _, _, _, _, _, _, needL, ok := parseWhatFlags(what)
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
	return s.buildDebugInfo(raw, what)
}

// GetFuncInfo inspects function Value fn according to what (matching lua_getinfo with ">...").
func (s *State) GetFuncInfo(fn Value, what string) (*DebugInfo, bool) {
	if !s.ready() || !fn.IsFunction() {
		return nil, false
	}
	_, _, _, _, _, _, _, needL, ok := parseWhatFlags(what)
	if !ok {
		return nil, false
	}
	raw, found, err := s.vm.GetDebugInfo(nil, -1, fn, true, needL)
	if err != nil || !found {
		return nil, false
	}
	return s.buildDebugInfo(raw, what)
}

// GetLocal reads local variable n (1-based; negative indices read hidden varargs) at 0-based
// stack level (matching PUC-Rio lua_getlocal).
func (s *State) GetLocal(level, n int) (string, Value, bool) {
	if !s.ready() {
		return "", Nil(), false
	}
	frameIdx := s.vm.FrameIndexAtLevel(nil, level)
	if frameIdx < 0 {
		return "", Nil(), false
	}
	return s.vm.GetLocal(nil, frameIdx, n)
}

// GetFuncParam returns the 1-based parameter name of Lua function fn (matching lua_getlocal(L, NULL, n)).
func (s *State) GetFuncParam(fn Value, n int) (string, bool) {
	if !s.ready() {
		return "", false
	}
	return s.vm.GetFuncParamName(fn, n)
}

// SetLocal writes val to local variable n (1-based; negative indices write hidden varargs) at
// 0-based stack level (matching PUC-Rio lua_setlocal).
func (s *State) SetLocal(level, n int, val Value) (string, bool) {
	if !s.ready() {
		return "", false
	}
	frameIdx := s.vm.FrameIndexAtLevel(nil, level)
	if frameIdx < 0 {
		return "", false
	}
	return s.vm.SetLocal(nil, frameIdx, n, val)
}

// GetUpvalue reads the 1-based n-th upvalue of Lua or Go closure fn (matching lua_getupvalue).
func (s *State) GetUpvalue(fn Value, n int) (string, Value, bool) {
	if !s.ready() {
		return "", Nil(), false
	}
	return s.vm.GetUpvalue(fn, n)
}

// SetUpvalue writes val to the 1-based n-th upvalue of Lua or Go closure fn with a GC write
// barrier (matching lua_setupvalue).
func (s *State) SetUpvalue(fn Value, n int, val Value) (string, bool) {
	if !s.ready() {
		return "", false
	}
	return s.vm.SetUpvalue(fn, n, val)
}

// UpvalueID returns the unique identity token for the 1-based n-th upvalue of fn (lua_upvalueid).
func (s *State) UpvalueID(fn Value, n int) (uintptr, bool) {
	if !s.ready() {
		return 0, false
	}
	id := s.vm.UpvalueID(fn, n)
	if id == 0 {
		return 0, false
	}
	return uintptr(id), true
}

// UpvalueJoin makes the 1-based n1-th upvalue of Lua closure fn1 refer to the 1-based n2-th
// upvalue of Lua closure fn2 with a GC write barrier (matching lua_upvaluejoin).
func (s *State) UpvalueJoin(fn1 Value, n1 int, fn2 Value, n2 int) bool {
	if !s.ready() {
		return false
	}
	return s.vm.UpvalueJoin(fn1, n1, fn2, n2) == nil
}
