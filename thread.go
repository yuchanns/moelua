package moelua

import (
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

// ThreadStatus identifies the lifecycle state of a Lua coroutine Thread.
type ThreadStatus = vm.ThreadStatus

const (
	ThreadOK        ThreadStatus = vm.ThreadOK
	ThreadSuspended ThreadStatus = vm.ThreadSuspended
	ThreadNormal    ThreadStatus = vm.ThreadNormal
	ThreadDead      ThreadStatus = vm.ThreadDead
)

// Thread is a 16-byte value-type handle referencing a Lua 5.5.1 coroutine inside its owning State.
// Hold a Pin(th.Value()) Handle if a Go-created Thread must stay alive across GCCollect
// without being referenced from Lua globals or tables.
type Thread struct {
	s   *State
	ref uint32
}

const (
	_ = uint(16 - unsafe.Sizeof(Thread{}))
	_ = uint(unsafe.Sizeof(Thread{}) - 16)
)

// IsZero reports whether th is the zero Thread value.
func (th Thread) IsZero() bool { return th.s == nil || th.ref == 0 }

func (th Thread) raw() *vm.Thread {
	if th.s == nil || th.ref == 0 {
		return nil
	}
	return th.s.vm.ThreadByRef(th.ref)
}

// Value returns the underlying Lua thread Value (or Nil() if zero).
func (th Thread) Value() Value {
	if th.ref == 0 {
		return vm.NilValue()
	}
	return vm.ThreadRefValue(th.ref)
}

// NewThread creates a new coroutine thread (matching lua_newthread / coroutine.create).
// With no arguments (or None()), returns an empty thread in status ThreadOK ready for
// Start+Resume or Call; with an entry function fn, binds fn and returns a ready coroutine.
func (s *State) NewThread(fn ...Value) (Thread, error) {
	if len(fn) == 0 || fn[0].IsNone() {
		raw, err := s.vm.NewEmptyThread()
		if err != nil {
			return Thread{}, s.notifyPanic(err)
		}
		return Thread{s: s, ref: raw.SelfRef()}, nil
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(fn[0])
	raw, err := s.vm.NewThread(fn[0])
	if err != nil {
		return Thread{}, s.notifyPanic(err)
	}
	return Thread{s: s, ref: raw.SelfRef()}, nil
}

// ThreadOf extracts a value-type Thread handle if v is a Lua thread.
func (s *State) ThreadOf(v Value) (Thread, bool) {
	if !v.IsThread() {
		return Thread{}, false
	}
	return Thread{s: s, ref: vm.ValueRef(v)}, true
}

// MainThread returns this State's main execution thread.
func (s *State) MainThread() Thread {
	mt := s.vm.MainThread()
	if mt == nil {
		return Thread{}
	}
	return Thread{s: s, ref: mt.SelfRef()}
}

// CurrentThread returns the currently executing thread and reports whether it is the main thread
// (matching lua_pushthread).
func (s *State) CurrentThread() (th Thread, isMain bool) {
	cur, main := s.vm.CurrentThread()
	if cur == nil {
		return Thread{}, false
	}
	return Thread{s: s, ref: cur.SelfRef()}, main
}

// Status returns the internal ThreadStatus of th.
func (th Thread) Status() ThreadStatus { return th.raw().Status() }

// ErrKind returns the Lua 5.5 status/error code of th (matching lua_status):
// ErrOK for a normal/ready thread, ErrYield for a yielded coroutine, or
// ErrRun/ErrMem/ErrErr after an uncaught error or inside AtPanic.
func (th Thread) ErrKind() ErrorKind { return th.raw().ErrKind() }

// StatusString returns Lua's coroutine.status(co) string ("suspended", "running", "normal", or "dead").
func (th Thread) StatusString() string { return th.raw().StatusString(&th.s.vm) }

// IsYieldable reports whether th can currently yield (matching lua_isyieldable).
func (th Thread) IsYieldable() bool { return th.raw().IsYieldable() }

// Start binds fn as the entry function of an empty or reset (ThreadOK) coroutine before Resume.
func (th Thread) Start(fn Value) error { return th.s.vm.SetThreadFunc(th.raw(), fn) }

// Resume starts or resumes th with args (matching lua_resume), returning the yielded or
// returned values alongside the thread's resulting ThreadStatus (ThreadSuspended on yield,
// ThreadDead on normal return or error).
func (th Thread) Resume(args ...Value) ([]Value, ThreadStatus, error) {
	res, _, err := th.s.vm.Resume(th.raw(), args...)
	return res, th.Status(), err
}

// Call invokes fn(args...) directly on thread th.
func (th Thread) Call(fn Value, args ...Value) ([]Value, error) {
	return th.s.vm.CallInThread(th.raw(), fn, args...)
}

// Close closes all pending <close> variables and open upvalues on th, clears its stack
// and frames, and resets th to reusable status ThreadOK (matching Lua 5.5.1 lua_closethread).
func (th Thread) Close() error { return th.s.vm.ResetThread(th.raw()) }

// CheckStack ensures th has at least extra additional stack slots (matching lua_checkstack).
func (th Thread) CheckStack(extra int) bool { return th.s.vm.CheckStackOn(th.raw(), extra) }

// SetHostHook installs or clears a Go-level debug hook on th (matching lua_sethook).
func (th Thread) SetHostHook(fn HostHookFunc, mask HookMask, count int) {
	_ = th.s.vm.SetHostHook(th.raw(), wrapHostHook(fn), mask, count)
}

// ClearHostHook removes any active debug hook on th.
func (th Thread) ClearHostHook() {
	_ = th.s.vm.SetHostHook(th.raw(), nil, 0, 0)
}

// HostHook returns the active Go-level hook function (or nil), mask, and count on th.
func (th Thread) HostHook() (HostHookFunc, HookMask, int) {
	raw, mask, cnt := th.s.vm.GetHostHook(th.raw())
	return unwrapHostHook(raw), mask, cnt
}

// HasStack reports whether an activation record exists at level on th (matching lua_getstack).
func (th Thread) HasStack(level int) bool { return th.s.vm.HasStack(th.raw(), level) }

// StackDepth returns the number of active call frames on th.
func (th Thread) StackDepth() int { return th.s.vm.StackDepth(th.raw()) }

// GetStackInfo inspects the activation record at level on th (matching lua_getstack + lua_getinfo).
func (th Thread) GetStackInfo(level int, what string) (DebugInfo, bool, error) {
	info, ok, err := th.s.vm.GetStackInfo(th.raw(), level, what)
	return info, ok, th.s.notifyPanic(err)
}

// GetLocal returns the name and value of local variable index at stack level on th.
func (th Thread) GetLocal(level, index int) (string, Value, bool) {
	return th.s.vm.GetLocal(th.raw(), level, index)
}

// SetLocal assigns val to local variable index at stack level on th and returns its name.
func (th Thread) SetLocal(level, index int, val Value) (string, bool) {
	return th.s.vm.SetLocal(th.raw(), level, index, val)
}
