package moelua

import "github.com/yuchanns/moelua/vm"

// ErrHookYield may be returned from a HostHookFunc during a HookLine or HookCount
// event on a yieldable coroutine to suspend execution with zero yielded values
// (matching PUC-Rio Lua 5.5.1 lua_yield(L, 0) / CIST_HOOKYIELD inside a C hook).
var ErrHookYield = vm.ErrHookYield

// HookMask selects which debug hook events are delivered to a HostHookFunc
// (matching PUC-Rio Lua 5.5.1 LUA_MASK* bits).
type HookMask = vm.HookMask

const (
	HookMaskCall  HookMask = vm.HookMaskCall
	HookMaskRet   HookMask = vm.HookMaskRet
	HookMaskLine  HookMask = vm.HookMaskLine
	HookMaskCount HookMask = vm.HookMaskCount
)

// HookEvent identifies the debug event delivered to a HostHookFunc.
type HookEvent = vm.HookEvent

const (
	HookCall     HookEvent = vm.HookCall
	HookReturn   HookEvent = vm.HookReturn
	HookLine     HookEvent = vm.HookLine
	HookCount    HookEvent = vm.HookCount
	HookTailCall HookEvent = vm.HookTailCall
)

// HostHookFunc is a Go-level debug hook installed via State.SetHostHook or Thread.SetHostHook
// (analogous to PUC-Rio lua_Hook / lua_sethook). line is the 1-based source line for HookLine
// events and -1 for other events. Returning ErrHookYield during HookLine or HookCount on a
// yieldable coroutine suspends the coroutine with zero yielded values.
type HostHookFunc func(s *State, event HookEvent, line int) error

// DebugInfo holds structured Lua 5.5 activation-record or function introspection metadata
// (matching PUC-Rio lua_Debug).
type DebugInfo = vm.DebugInfo

func wrapHostHook(fn HostHookFunc) vm.HostHookFunc {
	if fn == nil {
		return nil
	}
	return func(raw *vm.State, _ *vm.Thread, event vm.HookEvent, line int) error {
		return fn(fromVM(raw), event, line)
	}
}

// SetHostHook installs or clears a Go-level debug hook on the active thread
// (matching lua_sethook). Passing fn == nil or mask == 0 (with count <= 0) disables hooks.
func (s *State) SetHostHook(fn HostHookFunc, mask HookMask, count int) {
	_ = s.vm.SetHostHook(nil, wrapHostHook(fn), mask, count)
}

// HostHook reports the active hook mask and base instruction count on the active thread,
// along with whether a Go-level host hook is installed (matching lua_gethookmask / lua_gethookcount).
func (s *State) HostHook() (active bool, mask HookMask, count int) {
	fn, m, c := s.vm.HostHook(nil)
	return fn != nil, m, c
}

// StackDepth returns the number of active stack levels on the active thread.
func (s *State) StackDepth() int {
	return s.vm.StackDepth(nil)
}

// HasStack reports whether an activation record exists at level on the active thread
// (matching lua_getstack).
func (s *State) HasStack(level int) bool {
	return s.vm.HasStack(nil, level)
}

// GetStackInfo inspects the activation record at level on the active thread, filling
// only the fields requested by what (matching lua_getstack + lua_getinfo).
func (s *State) GetStackInfo(level int, what string) (DebugInfo, bool, error) {
	return s.vm.GetStackInfo(nil, level, what)
}

// GetFuncInfo inspects function fn without a stack frame (matching lua_getinfo with ">").
func (s *State) GetFuncInfo(fn Value, what string) (DebugInfo, error) {
	return s.vm.GetFuncInfo(fn, what)
}

// GetLocal returns the name and value of local variable idx (1-based; negative for hidden
// varargs) at stack level on the active thread (matching lua_getlocal).
func (s *State) GetLocal(level, idx int) (string, Value, bool) {
	return s.vm.GetLocal(nil, level, idx)
}

// SetLocal assigns val to local variable idx at stack level on the active thread and
// returns its name (matching lua_setlocal).
func (s *State) SetLocal(level, idx int, val Value) (string, bool) {
	return s.vm.SetLocal(nil, level, idx, val)
}

// GetFuncParam returns the name of 1-based parameter idx of Lua closure fn
// (matching lua_getlocal(L, NULL, idx)).
func (s *State) GetFuncParam(fn Value, idx int) (string, bool) {
	return s.vm.GetFuncParam(fn, idx)
}

// GetUpvalue returns the name and value of 1-based upvalue idx on fn (matching lua_getupvalue).
func (s *State) GetUpvalue(fn Value, idx int) (string, Value, bool) {
	return s.vm.GetUpvalue(fn, idx)
}

// SetUpvalue updates 1-based upvalue idx on fn and returns its name (matching lua_setupvalue).
func (s *State) SetUpvalue(fn Value, idx int, val Value) (string, bool) {
	return s.vm.SetUpvalue(fn, idx, val)
}

// UpvalueID returns a unique identifier for 1-based upvalue idx of fn (matching lua_upvalueid).
func (s *State) UpvalueID(fn Value, idx int) (uintptr, bool) {
	return s.vm.UpvalueID(fn, idx)
}

// UpvalueJoin makes the idx1-th upvalue of Lua closure fn1 share the idx2-th upvalue of fn2
// (matching lua_upvaluejoin).
func (s *State) UpvalueJoin(fn1 Value, idx1 int, fn2 Value, idx2 int) error {
	return s.vm.UpvalueJoin(fn1, idx1, fn2, idx2)
}

// Traceback returns a Lua 5.5 formatted stack traceback for th (or the active thread
// when th is zero), matching luaL_traceback.
func (s *State) Traceback(th Thread, msg string, level int) string {
	var rawTh *vm.Thread
	if th.ref != 0 {
		if th.s != s {
			return ""
		}
		rawTh = s.vm.ThreadByRef(th.ref)
	}
	return s.vm.Traceback(rawTh, msg, level)
}

// Where returns the Lua source location prefix ("shortsrc:line: ") for the caller
// at level (matching luaL_where).
func (s *State) Where(level int) string {
	return s.vm.Where(level)
}
