package moelua

import "github.com/yuchanns/moelua/internal/vm"

// ProtectedContFunc is a Go continuation invoked after a yieldable protected call
// scheduled by State.CallProtectedK or State.CallProtectedKWithHandler completes on the
// same active native call frame (analogous to PUC-Rio lua_KFunction for lua_pcallk).
//
// When the protected call succeeded, err is nil and results holds its return values.
// When the protected call caught a Lua error, results is nil and err is the *LuaError
// snapshot (preserving the caught error Value, ErrorKind, and Go cause); that snapshot
// Value remains GC-rooted for the entire duration of k even if Lua mutates the live
// stack slot via debug.setlocal (unlike C lua_pcallk, which reads the current stack top).
type ProtectedContFunc func(s *State, results []Value, err error) ([]Value, error)

// Call invokes fn(args...) on th (analogous to PUC-Rio lua_call on an arbitrary thread).
// Calling on a suspended thread or a dead thread with a pending error returns an error.
func (th *Thread) Call(fn Value, args ...Value) ([]Value, error) {
	if !th.ready() {
		return nil, ErrStateClosed
	}
	return th.state.vm.CallOnThread(th.raw, fn, args...)
}

// Call1 invokes fn(args...) on th and returns its first result (or Nil if none).
func (th *Thread) Call1(fn Value, args ...Value) (Value, error) {
	if !th.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return th.state.vm.Call1OnThread(th.raw, fn, args...)
}

// CallProtected invokes fn(args...) in protected mode on th with optional Lua function
// message handler msgh (pass Nil() for none), analogous to PUC-Rio lua_pcall(co, ...).
func (th *Thread) CallProtected(fn Value, msgh Value, args ...Value) ([]Value, error) {
	if !th.ready() {
		return nil, ErrStateClosed
	}
	return th.state.vm.CallProtectedOnThread(th.raw, fn, msgh, args...)
}

// CallProtected1 invokes fn(args...) in protected mode on th with optional Lua function
// message handler msgh and returns its first result (or Nil if none).
func (th *Thread) CallProtected1(fn Value, msgh Value, args ...Value) (Value, error) {
	if !th.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return th.state.vm.CallProtected1OnThread(th.raw, fn, msgh, args...)
}

// CallProtectedWithHandler invokes fn(args...) in protected mode on th with an optional Go
// MessageHandler (pass nil for none).
func (th *Thread) CallProtectedWithHandler(fn Value, msgh MessageHandler, args ...Value) ([]Value, error) {
	if !th.ready() {
		return nil, ErrStateClosed
	}
	return th.state.vm.CallProtectedOnThreadWithOwnerHandler(th.raw, fn, msgh, args...)
}

// CallProtected1WithHandler invokes fn(args...) in protected mode on th with an optional Go
// MessageHandler and returns its first result (or Nil if none).
func (th *Thread) CallProtected1WithHandler(fn Value, msgh MessageHandler, args ...Value) (Value, error) {
	if !th.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return th.state.vm.CallProtected1OnThreadWithOwnerHandler(th.raw, fn, msgh, args...)
}

// StackValues returns a snapshot of the live Lua values on th's active stack frame
// (analogous to PUC-Rio lua_gettop(co) + lua_xmove inspection):
//   - Empty thread (NewThread()): empty
//   - Fresh unstarted coroutine (NewThread(fn)): [fn]
//   - Suspended / running / normal / unclosed errored dead thread with active frames:
//     all visible live slots on the top frame (plus any off-stack dead error such as OOM)
//   - Dead thread with pending error and no frames: [errVal]
//   - Dead thread (normal return or closed): empty
func (th *Thread) StackValues() ([]Value, error) {
	if !th.ready() {
		return nil, ErrStateClosed
	}
	return th.state.vm.ThreadStackValues(th.raw)
}

// CurrentThread returns the currently executing Thread and whether it is the State's main
// thread (matching PUC-Rio lua_pushthread / coroutine.running). Returns (nil, false) if
// s is nil or closed.
func (s *State) CurrentThread() (*Thread, bool) {
	if !s.ready() {
		return nil, false
	}
	raw, isMain := s.vm.CurrentThread()
	if raw == nil {
		return nil, false
	}
	return &Thread{state: s, raw: raw}, isMain
}

// MainThread returns the State's main Thread (LUA_RIDX_MAINTHREAD), or nil if s is closed.
func (s *State) MainThread() *Thread {
	if !s.ready() {
		return nil
	}
	raw := s.vm.MainThread()
	if raw == nil {
		return nil
	}
	return &Thread{state: s, raw: raw}
}

// IsMain reports whether th is its owning State's main thread (false if nil or closed).
func (th *Thread) IsMain() bool {
	if !th.ready() {
		return false
	}
	return th.raw == th.state.vm.MainThread()
}

// IsYieldable reports whether the currently executing Thread can yield (matching
// PUC-Rio lua_isyieldable / coroutine.isyieldable()). Returns false if s is closed.
func (s *State) IsYieldable() bool {
	if !s.ready() {
		return false
	}
	return s.vm.IsYieldable()
}

// IsYieldable reports whether th can yield (matching PUC-Rio lua_isyieldable(co) /
// coroutine.isyieldable(co)). Returns false if th is nil or its State is closed.
func (th *Thread) IsYieldable() bool {
	if !th.ready() {
		return false
	}
	return th.raw.IsYieldable()
}

// Yield suspends the currently executing yieldable coroutine from an active Go callback
// and yields vals to its resumer (analogous to PUC-Rio lua_yield).
//
// Return the returned error directly from the Go callback (e.g., `return nil, s.Yield(v)`).
// When the coroutine is resumed, the resume arguments become the callback's return values
// after closing any to-be-closed resources registered on the callback's frame. Calling Yield
// on a non-yieldable thread returns a Lua runtime error ("attempt to yield from outside a
// coroutine" on the main thread, or "attempt to yield across a C-call boundary" inside a
// non-yieldable Go call). Inside a HookLine or HookCount host hook with zero values, Yield
// returns ErrHookYield.
func (s *State) Yield(vals ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.Yield(vals...)
}

// YieldK suspends the currently executing yieldable coroutine from an active Go callback,
// yielding vals to its resumer and scheduling k to run on the same active native frame
// when resumed (analogous to PUC-Rio lua_yieldk).
//
// Return the returned error directly from the Go callback (e.g., `return nil, s.YieldK(k, v)`).
// Any Go closure state captured by k persists across the yield without C stack slots, and
// k retains access to the native callback's upvalues (s.Upvalue / s.SetUpvalue) and open
// CloseScope to-be-closed variables. When resumed, k receives the resume arguments and may
// return normal results, return an error, or chain another Yield, YieldK, CallK, or
// CallProtectedK. If k is nil, YieldK behaves identically to Yield.
func (s *State) YieldK(k GoFunc, vals ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.YieldKOwner(k, vals...)
}

// CallK schedules a yieldable unprotected call to fn(args...) from an active Go callback
// and invokes k with fn's results on the same active native frame (analogous to PUC-Rio
// lua_callk).
//
// Return the returned error directly from the Go callback (e.g., `return nil, s.CallK(fn, k, args...)`).
// Unlike State.Call, CallK does not increment the thread's non-yieldable call count (nny),
// so fn (and any nested Lua or continuation-using Go calls it makes) may yield freely; k
// runs on the same frame after fn completes and may chain further continuations. If k is
// nil, fn's return values are forwarded directly as the callback's return values. If fn
// raises an error, k is not invoked and the error unwinds normally.
func (s *State) CallK(fn Value, k GoFunc, args ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.CallKOwner(fn, k, args...)
}

// CallProtectedK schedules a yieldable protected call to fn(args...) with an optional Lua
// message handler msgh (pass Nil() for none) from an active Go callback, and invokes k on
// the same active native frame with either (results, nil) or (nil, *LuaError) (analogous
// to PUC-Rio lua_pcallk).
//
// Return the returned error directly from the Go callback. The protected boundary does not
// add a synthetic visible frame to debug.getinfo/traceback or HookCall/HookReturn, restores
// the enclosing error handler before invoking k, and allows fn and any unwound <close>
// metamethods to yield when running on a yieldable coroutine. Errors with ErrorMemory or
// ErrorHandler bypass msgh per Lua 5.5.1 §2.3, and coroutine self-closing bypasses the
// protected boundary to unwind the coroutine immediately.
func (s *State) CallProtectedK(fn Value, msgh Value, k ProtectedContFunc, args ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.CallProtectedKOwner(fn, msgh, k, args...)
}

// CallProtectedKWithHandler schedules a yieldable protected call to fn(args...) with an
// optional Go MessageHandler (pass nil for none) from an active Go callback, and invokes k
// on the same active native frame with either (results, nil) or (nil, *LuaError).
//
// Return the returned error directly from the Go callback. The Go message handler executes
// while the failing call stack is still live and stays isolated per protected frame even
// when multiple coroutines interleave yields.
func (s *State) CallProtectedKWithHandler(fn Value, msgh MessageHandler, k ProtectedContFunc, args ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.CallProtectedKWithOwnerHandler(fn, msgh, k, args...)
}
