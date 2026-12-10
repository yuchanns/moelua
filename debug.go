package moelua

import "github.com/yuchanns/moelua/vm"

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

// DebugInfo holds activation-record or function metadata returned by GetStackInfo / GetFuncInfo
// (matching Lua 5.5.1 lua_Debug).
type DebugInfo = vm.DebugInfo

func wrapHostHook(fn HostHookFunc) vm.HostHookFunc {
	if fn == nil {
		return nil
	}
	return func(raw *vm.State, _ *vm.Thread, event vm.HookEvent, line int) error {
		return fn(fromVM(raw), event, line)
	}
}

func unwrapHostHook(raw vm.HostHookFunc) HostHookFunc {
	if raw == nil {
		return nil
	}
	return func(s *State, event HookEvent, line int) error {
		return raw(&s.vm, nil, event, line)
	}
}

// SetHostHook installs or clears a Go-level debug hook on the active thread
// (matching lua_sethook). Passing fn == nil or mask == 0 (with count <= 0) disables hooks.
func (s *State) SetHostHook(fn HostHookFunc, mask HookMask, count int) {
	_ = s.vm.SetHostHook(nil, wrapHostHook(fn), mask, count)
}

// ClearHostHook removes any active debug hook on the active thread.
func (s *State) ClearHostHook() {
	_ = s.vm.SetHostHook(nil, nil, 0, 0)
}

// HostHook returns the active Go-level hook function (or nil), mask, and count on the active thread
// (matching lua_gethook / lua_gethookmask / lua_gethookcount).
func (s *State) HostHook() (HostHookFunc, HookMask, int) {
	raw, mask, cnt := s.vm.GetHostHook(nil)
	return unwrapHostHook(raw), mask, cnt
}

// Traceback returns a Lua 5.5.1 formatted stack traceback for th (or the active thread when
// th is zero), matching luaL_traceback(L, L1, msg, level).
func (s *State) Traceback(th Thread, msg string, level int) string {
	var rawTh *vm.Thread
	if !th.IsZero() {
		if th.s != s {
			return ""
		}
		rawTh = th.raw()
	}
	return s.vm.Traceback(rawTh, msg, level)
}

// HasStack reports whether an activation record exists at level on the active thread
// (matching lua_getstack).
func (s *State) HasStack(level int) bool { return s.vm.HasStack(nil, level) }

// StackDepth returns the number of active call frames on the active thread.
func (s *State) StackDepth() int { return s.vm.StackDepth(nil) }

// GetStackInfo inspects the activation record at level on the active thread
// (matching lua_getstack + lua_getinfo).
func (s *State) GetStackInfo(level int, what string) (DebugInfo, bool, error) {
	info, ok, err := s.vm.GetStackInfo(nil, level, what)
	return info, ok, s.notifyPanic(err)
}

// GetFuncInfo inspects function fn without consulting the call stack (matching lua_getinfo(">"+what)).
func (s *State) GetFuncInfo(fn Value, what string) (DebugInfo, error) {
	info, err := s.vm.GetFuncInfo(fn, what)
	return info, s.notifyPanic(err)
}

// GetFuncParam returns the 1-based parameter name of Lua function fn (matching lua_getlocal(L, NULL, n)).
func (s *State) GetFuncParam(fn Value, index int) (string, bool) {
	return s.vm.GetFuncParam(fn, index)
}

// GetLocal returns the name and value of local variable index at stack level on the active thread
// (matching lua_getlocal; negative indices inspect varargs).
func (s *State) GetLocal(level, index int) (string, Value, bool) {
	return s.vm.GetLocal(nil, level, index)
}

// SetLocal assigns val to local variable index at stack level on the active thread and returns
// its name (matching lua_setlocal).
func (s *State) SetLocal(level, index int, val Value) (string, bool) {
	return s.vm.SetLocal(nil, level, index, val)
}

// GetUpvalue returns the name and value of 1-based upvalue index of function fn
// (matching lua_getupvalue).
func (s *State) GetUpvalue(fn Value, index int) (string, Value, bool) {
	return s.vm.GetUpvalue(fn, index)
}

// SetUpvalue assigns val to 1-based upvalue index of function fn with GC write barrier
// and returns its name (matching lua_setupvalue).
func (s *State) SetUpvalue(fn Value, index int, val Value) (string, bool) {
	return s.vm.SetUpvalue(fn, index, val)
}

// UpvalueID returns a unique identifier for the 1-based upvalue index of closure fn
// (matching lua_upvalueid).
func (s *State) UpvalueID(fn Value, index int) (uint64, bool, error) {
	id, ok, err := s.vm.UpvalueID(fn, index)
	return id, ok, s.notifyPanic(err)
}

// UpvalueJoin makes the idx1-th upvalue of fn1 share the idx2-th upvalue of fn2
// with GC write barrier (matching lua_upvaluejoin).
func (s *State) UpvalueJoin(fn1 Value, idx1 int, fn2 Value, idx2 int) error {
	return s.notifyPanic(s.vm.UpvalueJoin(fn1, idx1, fn2, idx2))
}
