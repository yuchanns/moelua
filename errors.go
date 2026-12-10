package moelua

import "github.com/yuchanns/moelua/vm"

// ErrInstructionLimit is returned when Lua execution exceeds the configured
// instruction step budget (WithInstructionLimit / SetInstructionLimit).
// It cannot be caught by Lua pcall/xpcall or coroutine.resume.
var ErrInstructionLimit = vm.ErrInstructionLimit

// ErrHookYield may be returned from a HostHookFunc during a HookLine or HookCount
// event on a yieldable coroutine to suspend execution with zero yielded values
// (matching PUC-Rio Lua 5.5.1 lua_yield(L, 0) / CIST_HOOKYIELD inside a C hook).
var ErrHookYield = vm.ErrHookYield

// ErrYielded is the coroutine yield sentinel returned by Yield, YieldCont, CallCont,
// PCallCont, and ProtectedCall when a coroutine suspends. Host functions observing
// errors.Is(err, ErrYielded) from CallCont or PCallCont must return it immediately to the VM.
var ErrYielded = vm.ErrYielded

// ErrorKind classifies a Lua 5.5.1 status or error code (matching lua.h LUA_OK..LUA_ERRFILE).
type ErrorKind = vm.ErrorKind

const (
	ErrOK     ErrorKind = vm.ErrOK
	ErrYield  ErrorKind = vm.ErrYield
	ErrRun    ErrorKind = vm.ErrRun
	ErrSyntax ErrorKind = vm.ErrSyntax
	ErrMem    ErrorKind = vm.ErrMem
	ErrErr    ErrorKind = vm.ErrErr
	ErrFile   ErrorKind = vm.ErrFile
)

// LuaError is a structured Lua 5.5.1 error carrying the raised Value (Val), status
// classification (Kind), and optional underlying Go Cause error.
// Inspect via errors.AsType[*moelua.LuaError](err).
type LuaError = vm.LuaError
