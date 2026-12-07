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

// Thread is a 16-byte value-type handle referencing a Lua 5.5 coroutine inside its owning State.
// Hold a Pin(th.Value()) Handle if a Go-created Thread must stay alive across CollectGarbage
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

// Raw returns the underlying *vm.Thread for low-level integration (or nil if zero).
func (th Thread) Raw() *vm.Thread { return th.raw() }

// NewThread creates a new coroutine thread (matching lua_newthread / coroutine.create).
// With no arguments (or None()), returns an empty thread in status ThreadOK ready for
// Start+Resume or Call; with an entry function fn, binds fn and returns a suspended thread.
func (s *State) NewThread(fn ...Value) (Thread, error) {
	if len(fn) == 0 || fn[0].IsNone() {
		raw, err := s.vm.NewEmptyThread()
		if err != nil {
			return Thread{}, err
		}
		return Thread{s: s, ref: raw.SelfRef()}, nil
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(fn[0])
	raw, err := s.vm.NewThread(fn[0])
	if err != nil {
		return Thread{}, err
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

// MainThread returns this State's main execution thread (registry[LUA_RIDX_MAINTHREAD]).
func (s *State) MainThread() Thread {
	mt := s.vm.MainThread()
	if mt == nil {
		return Thread{}
	}
	return Thread{s: s, ref: mt.SelfRef()}
}

// CurrentThread returns the currently active execution thread on this State.
func (s *State) CurrentThread() Thread {
	cur := s.vm.CurrentThread()
	if cur == nil {
		return Thread{}
	}
	return Thread{s: s, ref: cur.SelfRef()}
}

// Status returns the internal ThreadStatus of th (matching lua_status).
func (th Thread) Status() ThreadStatus {
	return th.raw().Status()
}

// StatusString returns Lua's coroutine.status(co) string ("suspended", "running", "normal", or "dead").
func (th Thread) StatusString() string {
	return th.raw().StatusString(&th.s.vm)
}

// IsYieldable reports whether th can currently yield (matching lua_isyieldable).
func (th Thread) IsYieldable() bool {
	return th.raw().IsYieldable()
}

// Start sets fn as the entry function of an idle or closed (ThreadOK) thread before Resume.
func (th Thread) Start(fn Value) error {
	return th.s.vm.SetThreadEntry(th.raw(), fn)
}

// Resume starts or resumes th with args (matching lua_resume), returning the yielded or
// returned values alongside the thread's resulting ThreadStatus (ThreadSuspended on yield,
// ThreadDead on normal return or error).
func (th Thread) Resume(args ...Value) (results []Value, status ThreadStatus, err error) {
	res, _, err := th.s.vm.Resume(th.raw(), args...)
	return res, th.Status(), err
}

// Call invokes fn(args...) on thread th.
func (th Thread) Call(fn Value, args ...Value) ([]Value, error) {
	return th.s.vm.CallInThread(th.raw(), fn, args...)
}

// Close closes all pending <close> variables and open upvalues on th, clears its stack
// and frames, and resets th to reusable status ThreadOK (matching Lua 5.5 lua_closethread).
func (th Thread) Close() error {
	return th.s.vm.ResetThread(th.raw())
}

// SetHostHook installs or clears a Go-level debug hook on th (matching lua_sethook).
func (th Thread) SetHostHook(fn HostHookFunc, mask HookMask, count int) {
	_ = th.s.vm.SetHostHook(th.raw(), wrapHostHook(fn), mask, count)
}

// HostHook reports whether a Go-level hook is active on th along with its mask and count.
func (th Thread) HostHook() (active bool, mask HookMask, count int) {
	fn, m, c := th.s.vm.HostHook(th.raw())
	return fn != nil, m, c
}

// CheckStack ensures th can accommodate at least extra additional stack slots (matching lua_checkstack).
func (th Thread) CheckStack(extra int) bool {
	return th.s.vm.CheckStack(th.raw(), extra)
}

// StackDepth returns the number of active stack levels on th.
func (th Thread) StackDepth() int {
	return th.s.vm.StackDepth(th.raw())
}

// HasStack reports whether an activation record exists at level on th (matching lua_getstack).
func (th Thread) HasStack(level int) bool {
	return th.s.vm.HasStack(th.raw(), level)
}

// GetStackInfo inspects the activation record at level on th (matching lua_getstack + lua_getinfo).
func (th Thread) GetStackInfo(level int, what string) (DebugInfo, bool, error) {
	return th.s.vm.GetStackInfo(th.raw(), level, what)
}

// GetLocal returns the name and value of local variable idx at stack level on th.
func (th Thread) GetLocal(level, idx int) (string, Value, bool) {
	return th.s.vm.GetLocal(th.raw(), level, idx)
}

// SetLocal assigns val to local variable idx at stack level on th and returns its name.
func (th Thread) SetLocal(level, idx int, val Value) (string, bool) {
	return th.s.vm.SetLocal(th.raw(), level, idx, val)
}
