package moelua

import (
	"errors"
	"fmt"

	"github.com/yuchanns/moelua/vm"
)

// ThreadStatus identifies the lifecycle state of a Lua coroutine Thread.
type ThreadStatus = vm.ThreadStatus

const (
	ThreadOK        ThreadStatus = vm.ThreadOK        // fresh/reset coroutine (ready to start) or running
	ThreadSuspended ThreadStatus = vm.ThreadSuspended // suspended via coroutine.yield / Yield / YieldCont
	ThreadNormal    ThreadStatus = vm.ThreadNormal    // active coroutine resuming another coroutine
	ThreadDead      ThreadStatus = vm.ThreadDead      // finished, errored, or closed
)

// ContFunc is a host continuation function invoked when a yieldable CallCont, PCallCont,
// or YieldCont resumes (or when PCallCont catches an error).
// status is ErrYield when resumed from a yield, ErrOK on synchronous completion, or
// ErrRun / ErrMem / ErrErr when PCallCont catches an error (with args containing the error Value).
type ContFunc func(s *State, status ErrorKind, args ...Value) ([]Value, error)

// hostContAdapter bridges a moelua.ContFunc to vm.NativeContinuation.
type hostContAdapter struct {
	k ContFunc
}

func (a *hostContAdapter) Resume(raw *vm.State, _ *vm.Thread, status int, vals []vm.Value) ([]vm.Value, error) {
	if a.k == nil {
		return vals, nil
	}
	res, err := a.k(wrapVMState(raw), ErrorKind(status), vals...)
	return res, toVMError(err)
}

func (a *hostContAdapter) Abort(_ *vm.State, _ *vm.Thread, _ vm.Value, _ bool, _ bool) error {
	return nil
}

// Thread is a handle to a Lua 5.5 coroutine bound to a State.
// Hold a Pin(th.Value()) handle if a Go-created Thread must stay alive across
// GCCollect() without being referenced from Lua globals/tables.
type Thread struct {
	state *State
	raw   *vm.Thread
}

func (th *Thread) ready() bool {
	return th != nil && th.raw != nil && th.state.ready()
}

// NewThread creates a new Lua coroutine on s (matching lua_newthread / coroutine.create).
// Passing 0 arguments creates an empty coroutine whose entry function is supplied as the
// first argument to its initial Resume call; passing 1 argument binds fn as the entry function.
func (s *State) NewThread(fn ...Value) (*Thread, error) {
	return s.TryNewThread(fn...)
}

// TryNewThread creates a new Lua coroutine on s under active memory controls.
// Passing 0 arguments creates an empty coroutine; passing 1 argument binds fn as the entry function.
func (s *State) TryNewThread(fn ...Value) (*Thread, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	if len(fn) > 1 {
		return nil, fmt.Errorf("moelua: NewThread accepts at most 1 entry function, got %d", len(fn))
	}
	if len(fn) == 0 {
		raw, err := s.vm.NewEmptyThread()
		if err != nil {
			return nil, s.wrapError(err, ErrMem)
		}
		return &Thread{state: s, raw: raw}, nil
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(fn[0])
	raw, err := s.vm.NewThread(fn[0])
	if err != nil {
		return nil, s.wrapError(err, ErrRun)
	}
	return &Thread{state: s, raw: raw}, nil
}

// ThreadOf wraps a Lua thread Value into a *Thread handle (returns nil if v is not a thread or s is closed).
func (s *State) ThreadOf(v Value) *Thread {
	if !s.ready() || !v.IsThread() {
		return nil
	}
	return &Thread{state: s, raw: s.vm.AsThread(v)}
}

// MainThread returns this State's main Lua thread (matching LUA_RIDX_MAINTHREAD), or nil if closed.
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

// CurrentThread returns the currently executing Lua thread and whether it is the main thread
// (matching lua_pushthread / coroutine.running).
func (s *State) CurrentThread() (th *Thread, isMain bool) {
	if !s.ready() {
		return nil, false
	}
	cur := s.vm.CurrentThread()
	if cur == nil {
		return nil, false
	}
	return &Thread{state: s, raw: cur}, cur == s.vm.MainThread()
}

// Value returns the underlying Lua thread Value (Nil if th is nil or its State is closed).
func (th *Thread) Value() Value {
	if !th.ready() {
		return Nil()
	}
	return vm.ThreadValue(th.raw)
}

// Raw returns the underlying *vm.Thread (nil if th is nil or its State is closed).
func (th *Thread) Raw() *vm.Thread {
	if !th.ready() {
		return nil
	}
	return th.raw
}

// Status returns the ThreadStatus of th (ThreadDead if nil or closed).
func (th *Thread) Status() ThreadStatus {
	if !th.ready() {
		return ThreadDead
	}
	return th.raw.Status()
}

// StatusString returns Lua's coroutine.status(co) string ("suspended", "running", "normal", or "dead").
func (th *Thread) StatusString() string {
	if !th.ready() {
		return "dead"
	}
	return th.raw.StatusString(th.state.vm)
}

// Resume starts or resumes th with args (matching lua_resume).
// If th is a freshly created empty thread (from NewThread() with 0 args) or was Reset(),
// args[0] is treated as the entry function and args[1:] as its arguments.
// Returns (results, status, err) where status is ThreadSuspended on yield, ThreadDead when
// a coroutine finishes or errors, or ThreadOK when an idle main thread finishes cleanly.
func (th *Thread) Resume(args ...Value) ([]Value, ThreadStatus, error) {
	if !th.ready() {
		return nil, ThreadDead, ErrStateClosed
	}
	var (
		res []Value
		err error
	)
	if th.state.vm.IsThreadEmpty(th.raw) && len(args) > 0 {
		res, _, err = th.state.vm.ResumeWithFunc(th.raw, args[0], args[1:]...)
	} else {
		res, _, err = th.state.vm.Resume(th.raw, args...)
	}
	st := th.raw.Status()
	if err != nil {
		return nil, st, th.state.wrapError(err, ErrRun)
	}
	return res, st, nil
}

// ResumeFrom starts or resumes th from caller state from (matching lua_resume(L, from, ...)).
func (th *Thread) ResumeFrom(from *State, args ...Value) ([]Value, ThreadStatus, error) {
	if !th.ready() {
		return nil, ThreadDead, ErrStateClosed
	}
	if from != nil {
		if !from.ready() {
			return nil, th.Status(), ErrStateClosed
		}
		if from.vm != th.state.vm {
			return nil, th.Status(), fmt.Errorf("moelua: cannot resume thread from a different Lua VM")
		}
	}
	return th.Resume(args...)
}

// Close closes a suspended or dead coroutine and executes any pending <close>
// to-be-closed variable metamethods (analogous to coroutine.close).
func (th *Thread) Close() error {
	if !th.ready() {
		return ErrStateClosed
	}
	if err := th.state.vm.CloseThread(th.raw); err != nil {
		return th.state.wrapError(err, ErrRun)
	}
	return nil
}

// Reset closes all pending <close> variables on th and resets it to a clean, empty,
// resumable ThreadOK state (matching PUC-Rio lua_closethread / lua_resetthread).
func (th *Thread) Reset() error {
	if !th.ready() {
		return ErrStateClosed
	}
	_, err := th.state.vm.ResetThread(th.raw)
	if err != nil {
		return th.state.wrapError(err, ErrRun)
	}
	return nil
}

// ResetFrom resets th on behalf of caller state from (matching lua_closethread(L, from)).
func (th *Thread) ResetFrom(from *State) error {
	if !th.ready() {
		return ErrStateClosed
	}
	if from != nil {
		if !from.ready() {
			return ErrStateClosed
		}
		if from.vm != th.state.vm {
			return fmt.Errorf("moelua: cannot reset thread from a different Lua VM")
		}
	}
	return th.Reset()
}

// ProtectedCall invokes fn(args...) in protected mode with optional message handler errHandler
// (matching PUC-Rio lua_pcall). Pass Nil() for errHandler if no message handler is needed.
// Catchable errors are returned as structured *LuaError values with exact ErrorKind
// (ErrRun, ErrMem, or ErrErr) and do not invoke AtPanic.
func (s *State) ProtectedCall(fn Value, errHandler Value, args ...Value) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	hasMsgh := !errHandler.IsNil() && !errHandler.IsNone()
	res, errObj, status, abortErr := s.vm.CallProtectedStatusOnThread(nil, fn, errHandler, hasMsgh, args...)
	if abortErr != nil {
		return nil, s.wrapError(abortErr, ErrRun)
	}
	if status != 0 {
		return nil, &LuaError{
			Kind:    ErrorKind(status),
			Value:   errObj,
			Message: s.FormatValue(errObj),
		}
	}
	return res, nil
}

// CallCont invokes fn(args...) across a yieldable host boundary (matching PUC-Rio lua_callk).
// If fn yields inside a yieldable coroutine, CallCont arms continuation k on the current native
// frame and returns (nil, vm.ErrNativeYield); return that error directly from the GoFunc.
// When fn completes synchronously without error and k != nil, k(s, ErrOK, results...) is invoked.
func (s *State) CallCont(fn Value, args []Value, k ContFunc) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	_, frameIdx := s.vm.CurrentNativeClosure()
	var cont vm.NativeContinuation
	if k != nil {
		cont = &hostContAdapter{k: k}
	}
	res, _, _, err := s.vm.CallYieldableOnThread(nil, frameIdx, fn, args, false, false, Nil(), cont)
	if err != nil {
		if vm.IsYieldError(err) {
			return nil, err
		}
		return nil, s.wrapError(err, ErrRun)
	}
	if k != nil {
		return k(s, ErrOK, res...)
	}
	return res, nil
}

// PCallCont invokes fn(args...) in protected mode across a yieldable host boundary
// (matching PUC-Rio lua_pcallk). Pass Nil() for errHandler if no message handler is needed.
// When fn yields, continuation k is armed and called upon resume with ErrYield (on normal
// completion) or the caught ErrorKind (ErrRun / ErrMem / ErrErr) with the error Value.
// When fn completes synchronously and k != nil, k is called with ErrOK (and results) or
// the caught ErrorKind (and error Value).
func (s *State) PCallCont(fn Value, errHandler Value, args []Value, k ContFunc) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	_, frameIdx := s.vm.CurrentNativeClosure()
	hasMsgh := !errHandler.IsNil() && !errHandler.IsNone()
	var cont vm.NativeContinuation
	if k != nil {
		cont = &hostContAdapter{k: k}
	}
	res, status, errObj, err := s.vm.CallYieldableOnThread(nil, frameIdx, fn, args, true, hasMsgh, errHandler, cont)
	if err != nil {
		if vm.IsYieldError(err) {
			return nil, err
		}
		return nil, s.wrapError(err, ErrRun)
	}
	if status != 0 {
		if k != nil {
			return k(s, ErrorKind(status), errObj)
		}
		return nil, &LuaError{
			Kind:    ErrorKind(status),
			Value:   errObj,
			Message: s.FormatValue(errObj),
		}
	}
	if k != nil {
		return k(s, ErrOK, res...)
	}
	return res, nil
}

// Yield suspends the current coroutine with results (matching PUC-Rio lua_yield).
// Return its result directly from a GoFunc: `return s.Yield(a, b)`.
func (s *State) Yield(results ...Value) ([]Value, error) {
	return s.YieldCont(results, nil)
}

// YieldCont suspends the current coroutine with results and schedules continuation k to
// run when the coroutine is resumed (matching PUC-Rio lua_yieldk).
// Return its result directly from a GoFunc: `return s.YieldCont(vals, k)`.
func (s *State) YieldCont(results []Value, k ContFunc) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	_, frameIdx := s.vm.CurrentNativeClosure()
	var cont vm.NativeContinuation
	if k != nil {
		cont = &hostContAdapter{k: k}
	}
	err := s.vm.YieldNativeCont(nil, frameIdx, results, cont)
	if err != nil {
		if vm.IsYieldError(err) {
			return nil, err
		}
		return nil, s.wrapError(err, ErrRun)
	}
	return nil, nil
}

// IsYieldable reports whether the currently executing Lua thread can yield (lua_isyieldable).
func (s *State) IsYieldable() bool {
	if !s.ready() {
		return false
	}
	return s.vm.IsYieldable()
}

// CloseValue directly invokes val's __close metamethod with errVal (nil/false is a no-op;
// non-closable values return an error).
func (s *State) CloseValue(val Value, errVal Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if err := s.vm.CloseValue(val, errVal); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// ToClose binds val to slot on the current native call frame's to-be-closed list
// (matching PUC-Rio lua_toclose). Bound values are closed in strict LIFO order upon
// CloseSlot, normal return, error unwind, coroutine Reset/Close, or YieldCont completion.
func (s *State) ToClose(slot int, val Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if err := s.vm.NativeToClose(slot, val); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// CloseSlot closes all to-be-closed bindings at or above slot on the current native call
// frame in strict LIFO order (matching PUC-Rio lua_closeslot).
func (s *State) CloseSlot(slot int) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if err := s.vm.NativeCloseSlot(slot); err != nil {
		if errors.Is(err, ErrStateClosed) {
			return err
		}
		return s.wrapError(err, ErrRun)
	}
	return nil
}
