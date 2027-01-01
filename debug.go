package moelua

import "github.com/yuchanns/moelua/internal/vm"

// DebugInfo holds activation-record or function metadata returned by GetStackInfo / GetFuncInfo
// (matching Lua 5.5.1 lua_Debug).
type DebugInfo = vm.DebugInfo

// SetHostHook installs or clears a Go-level debug hook on the currently executing thread
// (strictly honoring PUC-Rio lua_sethook mask/count semantics: count does not implicitly
// enable HookMaskCount, and passing fn == nil or mask == 0 disables hooks). As a Go host
// API safeguard, installing, replacing, or clearing a host hook also removes any stale Lua
// hook entry for the thread from registry._HOOKKEY.
func (s *State) SetHostHook(fn HostHookFunc, mask HookMask, count int) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.SetOwnerHostHook(nil, fn, mask, count)
}

// SetHostHook installs or clears a Go-level debug hook on th (matching State.SetHostHook).
func (th *Thread) SetHostHook(fn HostHookFunc, mask HookMask, count int) error {
	if !th.ready() {
		return ErrStateClosed
	}
	return th.state.vm.SetOwnerHostHook(th.raw, fn, mask, count)
}

// HostHook returns the active Go-level host hook (nil if none or if a Lua debug.sethook is
// active), hook mask, and base hook count on the currently executing thread (analogous to
// PUC-Rio lua_gethook / lua_gethookmask / lua_gethookcount).
func (s *State) HostHook() (HostHookFunc, HookMask, int, error) {
	if !s.ready() {
		return nil, 0, 0, ErrStateClosed
	}
	return s.vm.GetOwnerHostHook[*State](nil)
}

// HostHook returns the active Go-level host hook (nil if none or if a Lua debug.sethook is
// active), hook mask, and base hook count on th.
func (th *Thread) HostHook() (HostHookFunc, HookMask, int, error) {
	if !th.ready() {
		return nil, 0, 0, ErrStateClosed
	}
	return th.state.vm.GetOwnerHostHook[*State](th.raw)
}

// Traceback returns a Lua 5.5.1 formatted stack traceback for th (matching luaL_traceback).
func (th *Thread) Traceback(msg string, level int) (string, error) {
	if !th.ready() {
		return "", ErrStateClosed
	}
	return th.state.vm.Traceback(th.raw, msg, msg != "", level)
}

// HasStack reports whether a visible activation frame exists at 0-based level on the
// currently executing thread (analogous to PUC-Rio lua_getstack).
func (s *State) HasStack(level int) (bool, error) {
	if !s.ready() {
		return false, ErrStateClosed
	}
	return s.vm.HasStack(nil, level)
}

// HasStack reports whether a visible activation frame exists at 0-based level on th.
func (th *Thread) HasStack(level int) (bool, error) {
	if !th.ready() {
		return false, ErrStateClosed
	}
	return th.state.vm.HasStack(th.raw, level)
}

// StackDepth returns the number of visible activation frames on the currently executing thread.
func (s *State) StackDepth() (int, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.StackDepth(nil)
}

// StackDepth returns the number of visible activation frames on th.
func (th *Thread) StackDepth() (int, error) {
	if !th.ready() {
		return 0, ErrStateClosed
	}
	return th.state.vm.StackDepth(th.raw)
}

// GetStackInfo inspects the activation frame at 0-based level on the currently executing
// thread (analogous to PUC-Rio lua_getstack + lua_getinfo). Empty what selects "flnSrtu".
func (s *State) GetStackInfo(level int, what string) (DebugInfo, bool, error) {
	if !s.ready() {
		return DebugInfo{}, false, ErrStateClosed
	}
	return s.vm.GetStackInfo(nil, level, what)
}

// GetStackInfo inspects the activation frame at 0-based level on th. Empty what selects "flnSrtu".
func (th *Thread) GetStackInfo(level int, what string) (DebugInfo, bool, error) {
	if !th.ready() {
		return DebugInfo{}, false, ErrStateClosed
	}
	return th.state.vm.GetStackInfo(th.raw, level, what)
}

// GetFuncInfo inspects function value fn without consulting the call stack (analogous to
// PUC-Rio lua_getinfo(">"+what, ar)). Empty what selects "flnSrtu".
func (s *State) GetFuncInfo(fn Value, what string) (DebugInfo, error) {
	if !s.ready() {
		return DebugInfo{}, ErrStateClosed
	}
	return s.vm.GetFuncInfo(fn, what)
}

// GetFuncParam returns the 1-based parameter name of Lua closure fn (analogous to
// PUC-Rio lua_getlocal(L, NULL, index)).
func (s *State) GetFuncParam(fn Value, index int) (string, bool, error) {
	if !s.ready() {
		return "", false, ErrStateClosed
	}
	return s.vm.GetFuncParam(fn, index)
}

// GetLocal returns the name and value of local (index > 0) or hidden vararg (index < 0)
// at 0-based stack level on the currently executing thread (analogous to lua_getlocal).
func (s *State) GetLocal(level, index int) (string, Value, bool, error) {
	if !s.ready() {
		return "", vm.NilValue(), false, ErrStateClosed
	}
	return s.vm.GetLocal(nil, level, index)
}

// GetLocal returns the name and value of local (index > 0) or hidden vararg (index < 0)
// at 0-based stack level on th.
func (th *Thread) GetLocal(level, index int) (string, Value, bool, error) {
	if !th.ready() {
		return "", vm.NilValue(), false, ErrStateClosed
	}
	return th.state.vm.GetLocal(th.raw, level, index)
}

// SetLocal assigns val to local (index > 0) or hidden vararg (index < 0) at 0-based stack
// level on the currently executing thread and returns its name (analogous to lua_setlocal).
func (s *State) SetLocal(level, index int, val Value) (string, bool, error) {
	if !s.ready() {
		return "", false, ErrStateClosed
	}
	return s.vm.SetLocal(nil, level, index, val)
}

// SetLocal assigns val to local (index > 0) or hidden vararg (index < 0) at 0-based stack
// level on th and returns its name.
func (th *Thread) SetLocal(level, index int, val Value) (string, bool, error) {
	if !th.ready() {
		return "", false, ErrStateClosed
	}
	return th.state.vm.SetLocal(th.raw, level, index, val)
}

// GetFuncUpvalue returns the name and value of 1-based upvalue index of function fn
// (analogous to PUC-Rio lua_getupvalue).
func (s *State) GetFuncUpvalue(fn Value, index int) (string, Value, bool, error) {
	if !s.ready() {
		return "", vm.NilValue(), false, ErrStateClosed
	}
	return s.vm.GetFuncUpvalue(fn, index)
}

// SetFuncUpvalue assigns val to 1-based upvalue index of function fn with GC write barriers
// and returns its name (analogous to PUC-Rio lua_setupvalue).
func (s *State) SetFuncUpvalue(fn Value, index int, val Value) (string, bool, error) {
	if !s.ready() {
		return "", false, ErrStateClosed
	}
	return s.vm.SetFuncUpvalue(fn, index, val)
}

// UpvalueID returns the unique identity token for 1-based upvalue index of closure fn
// (analogous to PUC-Rio lua_upvalueid).
func (s *State) UpvalueID(fn Value, index int) (uint64, bool, error) {
	if !s.ready() {
		return 0, false, ErrStateClosed
	}
	return s.vm.UpvalueID(fn, index)
}

// UpvalueJoin makes the idx1-th upvalue of Lua closure fn1 share the idx2-th upvalue of
// Lua closure fn2 with GC write barriers (analogous to PUC-Rio lua_upvaluejoin).
func (s *State) UpvalueJoin(fn1 Value, idx1 int, fn2 Value, idx2 int) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.UpvalueJoin(fn1, idx1, fn2, idx2)
}
