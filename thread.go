package moelua

import (
	"fmt"

	"github.com/yuchanns/moelua/vm"
)

// ThreadStatus represents the execution status of a Lua 5.5 coroutine / thread.
type ThreadStatus = vm.ThreadStatus

const (
	ThreadOK        ThreadStatus = vm.ThreadOK
	ThreadSuspended ThreadStatus = vm.ThreadSuspended
	ThreadNormal    ThreadStatus = vm.ThreadNormal
	ThreadDead      ThreadStatus = vm.ThreadDead
)

// ContFunc is a resumable host continuation invoked after YieldCont, CallCont, or PCallCont
// (matching PUC-Rio Lua 5.5 lua_KFunction).
// status is ErrOK (synchronous completion), ErrYield (resumed after yield), or the caught
// ErrorKind (ErrRun, ErrMem, ErrErr) for PCallCont error handling.
type ContFunc func(s *State, status ErrorKind, vals ...Value) ([]Value, error)

type hostContAdapter struct {
	k ContFunc
}

func (a *hostContAdapter) Resume(raw *vm.State, _ *vm.Thread, status int, vals []vm.Value) ([]vm.Value, error) {
	res, err := a.k(wrapVMState(raw), ErrorKind(status), vals...)
	if vm.IsYieldError(err) {
		return nil, err
	}
	return res, toVMError(err)
}

func (a *hostContAdapter) Abort(_ *vm.State, _ *vm.Thread, _ vm.Value, _ bool, _ bool) error {
	return nil
}

// Thread is a typed handle to a Lua 5.5 coroutine / execution thread bound to a State.
// Note: Thread does not prevent GC collection of the underlying coroutine — keep it
// referenced from Lua or anchor it with State.Pin(th.Value()) if it must survive GC.
type Thread struct {
	state *State
	raw   *vm.Thread
}

// NewThread creates a new Lua coroutine on s under active memory controls
// (matching lua_newthread / coroutine.create). Passing 0 arguments creates an empty
// coroutine whose entry function is supplied as the first argument to its initial Resume
// call; passing 1 argument binds fn as the entry function.
func (s *State) NewThread(fn ...Value) (*Thread, error) {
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
		return nil, s.wrapError(err, ErrMem)
	}
	return &Thread{state: s, raw: raw}, nil
}

// ThreadOf wraps a Lua thread Value into a *Thread handle (returns nil if v is not a thread).
func (s *State) ThreadOf(v Value) *Thread {
	if !v.IsThread() {
		return nil
	}
	return &Thread{state: s, raw: s.vm.AsThread(v)}
}

// MainThread returns the main execution thread of s (matching LUA_RIDX_MAINTHREAD).
func (s *State) MainThread() *Thread {
	return &Thread{state: s, raw: s.vm.MainThread()}
}

// CurrentThread returns the currently executing thread and whether it is the main thread
// (matching lua_pushthread / coroutine.running).
func (s *State) CurrentThread() (th *Thread, isMain bool) {
	cur := s.vm.CurrentThread()
	return &Thread{state: s, raw: cur}, cur == s.vm.MainThread()
}

// Value returns the underlying Lua thread Value.
func (th *Thread) Value() Value {
	return vm.ThreadValue(th.raw)
}

// Raw returns the underlying *vm.Thread.
func (th *Thread) Raw() *vm.Thread {
	return th.raw
}

// Status returns th's current ThreadStatus (matching lua_status).
func (th *Thread) Status() ThreadStatus {
	return th.raw.Status()
}

// StatusString returns Lua's coroutine.status(co) string ("suspended", "running", "normal", or "dead").
func (th *Thread) StatusString() string {
	return th.raw.StatusString(th.state.vm)
}

// Resume starts or resumes th with args (matching lua_resume).
// If th is a freshly created empty thread (from NewThread() with 0 args) or was closed/reset
// via th.Close(), args[0] is treated as the entry function and args[1:] as its arguments.
// Returns (results, status, err) where status is ThreadSuspended on yield, ThreadDead when
// a coroutine finishes or errors, or ThreadOK when an idle main thread finishes cleanly.
func (th *Thread) Resume(args ...Value) ([]Value, ThreadStatus, error) {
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

// Close closes all pending <close> variables on th and resets it to a clean, empty,
// resumable ThreadOK state (matching PUC-Rio Lua 5.5 lua_closethread(L, from)).
// An optional caller state from may be passed and is validated against the same Lua VM.
func (th *Thread) Close(from ...*State) error {
	if len(from) > 1 {
		return fmt.Errorf("moelua: Thread.Close accepts at most 1 caller state, got %d", len(from))
	}
	if len(from) == 1 && from[0] != nil {
		if from[0].vm != th.state.vm {
			return fmt.Errorf("moelua: cannot close thread from a different Lua VM")
		}
	}
	_, err := th.state.vm.ResetThread(th.raw)
	if err != nil {
		return th.state.wrapError(err, ErrRun)
	}
	return nil
}

// ProtectedCall invokes fn(args...) in protected mode with optional message handler errHandler
// (matching PUC-Rio lua_pcall). Pass Nil() for errHandler if no message handler is needed.
// Catchable errors are returned as structured *LuaError values with exact ErrorKind
// (ErrRun, ErrMem, or ErrErr) and do not invoke AtPanic.
func (s *State) ProtectedCall(fn Value, errHandler Value, args ...Value) ([]Value, error) {
	hasMsgh := !errHandler.IsNoneOrNil()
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
		mark := s.vm.PinTempMark()
		for _, v := range res {
			s.vm.PinTemp(v)
		}
		defer s.vm.UnpinTemp(mark)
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
	_, frameIdx := s.vm.CurrentNativeClosure()
	hasMsgh := !errHandler.IsNoneOrNil()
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
			mark := s.vm.PinTempMark()
			s.vm.PinTemp(errObj)
			defer s.vm.UnpinTemp(mark)
			return k(s, ErrorKind(status), errObj)
		}
		return nil, &LuaError{
			Kind:    ErrorKind(status),
			Value:   errObj,
			Message: s.FormatValue(errObj),
		}
	}
	if k != nil {
		mark := s.vm.PinTempMark()
		for _, v := range res {
			s.vm.PinTemp(v)
		}
		defer s.vm.UnpinTemp(mark)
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
	_, frameIdx := s.vm.CurrentNativeClosure()
	var cont vm.NativeContinuation
	if k != nil {
		cont = &hostContAdapter{k: k}
	}
	if err := s.vm.YieldNativeCont(nil, frameIdx, results, cont); err != nil {
		if vm.IsYieldError(err) {
			return nil, err
		}
		return nil, s.wrapError(err, ErrRun)
	}
	return nil, vm.ErrNativeYield
}

// IsYieldable reports whether the currently executing Lua thread can yield (matching lua_isyieldable).
func (s *State) IsYieldable() bool {
	return s.vm.CurrentThread().IsYieldable()
}

// CloseValue directly invokes val's __close metamethod with errVal (matching Lua 5.5
// to-be-closed semantics). Nil, false, and None are no-ops; any other value without __close
// returns a Lua runtime error.
func (s *State) CloseValue(val Value, errVal Value) error {
	if err := s.vm.CloseValue(val, errVal); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// ToClose marks val on 1-based slot of the active native call frame as a Lua 5.5 <close>
// variable (matching PUC-Rio lua_toclose). Slots on the same frame must be strictly increasing;
// marked values are closed in strict LIFO order on CloseSlot, normal return, error unwind,
// or coroutine close.
func (s *State) ToClose(slot int, val Value) error {
	if err := s.vm.NativeToClose(slot, val); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// CloseSlot closes all <close> bindings at or above slot on the active native call frame in
// strict LIFO order (matching PUC-Rio lua_closeslot).
func (s *State) CloseSlot(slot int) error {
	if err := s.vm.NativeCloseSlot(slot); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}
