package moelua

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/yuchanns/moelua/vm"
)

// ErrorKind classifies Lua 5.5.1 status and error categories (lua.h: LUA_OK..LUA_ERRFILE).
type ErrorKind int

const (
	ErrOK     ErrorKind = vm.ErrOK     // 0: no error (LUA_OK)
	ErrYield  ErrorKind = vm.ErrYield  // 1: coroutine yielded (LUA_YIELD)
	ErrRun    ErrorKind = vm.ErrRun    // 2: runtime error (LUA_ERRRUN)
	ErrSyntax ErrorKind = vm.ErrSyntax // 3: syntax or binary chunk error (LUA_ERRSYNTAX)
	ErrMem    ErrorKind = vm.ErrMem    // 4: memory allocation error (LUA_ERRMEM)
	ErrErr    ErrorKind = vm.ErrErr    // 5: error while running message handler (LUA_ERRERR)
	ErrFile   ErrorKind = vm.ErrFile   // 6: file open/read error (LUA_ERRFILE)
)

// String returns a short human-readable label for k.
func (k ErrorKind) String() string {
	switch k {
	case ErrOK:
		return "ok"
	case ErrYield:
		return "yield"
	case ErrRun:
		return "runtime error"
	case ErrSyntax:
		return "syntax error"
	case ErrMem:
		return "memory error"
	case ErrErr:
		return "error in error handling"
	case ErrFile:
		return "file error"
	default:
		return fmt.Sprintf("error(%d)", int(k))
	}
}

// LuaError is a structured Lua 5.5.1 error carrying its Lua error category,
// raw Lua error Value (which may be any Lua type: string, table, number, userdata, etc.),
// human-readable Message, and optional underlying Cause.
//
// Use Go 1.27's errors.AsType[*moelua.LuaError](err) for zero-reflection inspection.
type LuaError struct {
	Kind    ErrorKind
	Value   Value
	Message string
	Cause   error
}

// Error implements error.
func (e *LuaError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return vm.FormatValue(e.Value)
}

// Unwrap returns the underlying error cause, if any.
func (e *LuaError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func isContextError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// toVMError translates a host *LuaError returned from a GoFunc/GoFunc1/ContFunc back into
// a *vm.LuaError so arbitrary non-string error Values propagate cleanly through Lua pcall/xpcall.
func toVMError(err error) error {
	if err == nil {
		return nil
	}
	if le, ok := errors.AsType[*LuaError](err); ok {
		return vm.NewLuaError(int(le.Kind), le.Value, le.Message, le.Cause)
	}
	return err
}

// wrapError normalizes any VM or compiler error into a structured *LuaError while preserving
// sentinel host errors (ErrInstructionLimit, ErrHookYield, yield sentinel,
// context.Canceled / context.DeadlineExceeded) directly.
func (s *State) wrapError(err error, defaultKind ErrorKind) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrInstructionLimit) ||
		errors.Is(err, ErrHookYield) || vm.IsYieldError(err) ||
		isContextError(err) {
		return err
	}
	if le, ok := errors.AsType[*LuaError](err); ok {
		return le
	}
	if vle, ok := errors.AsType[*vm.LuaError](err); ok {
		kind := ErrorKind(vle.ErrorKind())
		if kind == ErrRun && defaultKind != ErrRun && defaultKind != ErrOK {
			kind = defaultKind
		}
		msg := vle.Error()
		if !vle.Val.IsNoneOrNil() && msg == "" {
			msg = s.FormatValue(vle.Val)
		}
		return &LuaError{
			Kind:    kind,
			Value:   vle.Val,
			Message: msg,
			Cause:   vle.Unwrap(),
		}
	}
	kind := defaultKind
	if vm.IsMemoryError(err) {
		kind = ErrMem
	} else if kind == ErrOK {
		kind = ErrRun
	}
	msg := err.Error()
	val := None()
	if kind != ErrMem {
		if ls, ierr := s.vm.TryIntern(msg); ierr == nil {
			val = vm.StringValue(ls)
		}
	}
	return &LuaError{
		Kind:    kind,
		Value:   val,
		Message: msg,
		Cause:   err,
	}
}

func (s *State) notifyPanicIfUnprotected(err error) {
	if err == nil || s.atPanic == nil {
		return
	}
	if errors.Is(err, ErrInstructionLimit) ||
		errors.Is(err, ErrHookYield) || vm.IsYieldError(err) ||
		isContextError(err) {
		return
	}
	if !s.vm.HasProtectedFrame(nil) {
		s.atPanic(s, err)
	}
}

// RaiseError creates a Lua runtime error with message msg (analogous to lua_error with a string).
// Return the resulting error from a GoFunc to raise it in Lua.
func (s *State) RaiseError(msg string) error {
	val := None()
	if ls, err := s.vm.TryIntern(msg); err == nil {
		val = vm.StringValue(ls)
	}
	le := &LuaError{
		Kind:    ErrRun,
		Value:   val,
		Message: msg,
	}
	if s.vm.StackDepth(nil) == 0 {
		s.notifyPanicIfUnprotected(le)
	}
	return le
}

// RaiseValue creates a Lua runtime error carrying an arbitrary Lua Value (table, number,
// userdata, nil, etc.), analogous to lua_error. Return the resulting error from a GoFunc
// to propagate val intact to Lua pcall/xpcall or coroutine.resume.
func (s *State) RaiseValue(val Value) error {
	msg := s.FormatValue(val)
	le := &LuaError{
		Kind:    ErrRun,
		Value:   val,
		Message: msg,
	}
	if s.vm.StackDepth(nil) == 0 {
		s.notifyPanicIfUnprotected(le)
	}
	return le
}

// Where returns the Lua source location prefix ("short_src:line: ") for stack level
// (analogous to luaL_where). Returns "" if level has no Lua frame.
func (s *State) Where(level int) string {
	return s.vm.Where(level)
}

// Errorf formats a Lua runtime error prefixed with Where(1) (analogous to luaL_error).
func (s *State) Errorf(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if where := s.vm.Where(1); where != "" {
		msg = where + msg
	}
	return s.RaiseError(msg)
}

// ArgError formats a standard Lua 5.5 bad-argument error for 1-based argument narg
// (analogous to luaL_argerror), resolving the active function/method name and source location.
func (s *State) ArgError(narg int, extraMsg string) error {
	msg := s.vm.ArgError(narg, extraMsg).Error()
	if where := s.vm.Where(1); where != "" {
		msg = where + msg
	}
	return s.RaiseError(msg)
}

// TypeError formats a standard Lua 5.5 argument type-mismatch error for 1-based argument narg
// (analogous to luaL_typeerror), inspecting the active native call frame's argument list.
func (s *State) TypeError(narg int, tname string) error {
	got := None()
	if activeArgs := s.vm.ActiveNativeArgs(); narg >= 1 && narg <= len(activeArgs) {
		got = activeArgs[narg-1]
	}
	msg := s.vm.TypeError(narg, tname, got).Error()
	if where := s.vm.Where(1); where != "" {
		msg = where + msg
	}
	return s.RaiseError(msg)
}

func (s *State) typeErrorWithVal(narg int, tname string, got Value) error {
	msg := s.vm.TypeError(narg, tname, got).Error()
	if where := s.vm.Where(1); where != "" {
		msg = where + msg
	}
	return s.RaiseError(msg)
}

// ArgCheck returns nil if cond is true, or ArgError(narg, extraMsg) otherwise (luaL_argcheck).
func (s *State) ArgCheck(cond bool, narg int, extraMsg string) error {
	if cond {
		return nil
	}
	return s.ArgError(narg, extraMsg)
}

// ArgExpected returns nil if cond is true, or TypeError(narg, tname) otherwise (luaL_argexpected).
func (s *State) ArgExpected(cond bool, narg int, tname string) error {
	if cond {
		return nil
	}
	return s.TypeError(narg, tname)
}

func argAt(args []Value, narg int) (Value, bool) {
	if narg < 1 || narg > len(args) {
		return None(), false
	}
	return args[narg-1], true
}

// CheckAny verifies that 1-based argument narg is present (even if nil), matching luaL_checkany.
func (s *State) CheckAny(args []Value, narg int) (Value, error) {
	v, ok := argAt(args, narg)
	if !ok {
		return Nil(), s.ArgError(narg, "value expected")
	}
	return v, nil
}

// CheckType verifies that 1-based argument narg has Lua basic type expected (matching luaL_checktype).
func (s *State) CheckType(args []Value, narg int, expected ValueType) (Value, error) {
	v, ok := argAt(args, narg)
	if !ok || v.Type() != expected {
		return Nil(), s.typeErrorWithVal(narg, expected.String(), v)
	}
	return v, nil
}

// CheckString coerces 1-based argument narg to a Go string (accepting strings and numbers,
// matching luaL_checklstring).
func (s *State) CheckString(args []Value, narg int) (string, error) {
	v, ok := argAt(args, narg)
	if !ok {
		return "", s.typeErrorWithVal(narg, "string", None())
	}
	_, str, coerced, err := s.CoerceString(v)
	if err != nil {
		return "", err
	}
	if !coerced {
		return "", s.typeErrorWithVal(narg, "string", v)
	}
	return str, nil
}

// OptString returns def if 1-based argument narg is absent or nil, else CheckString(args, narg).
func (s *State) OptString(args []Value, narg int, def string) (string, error) {
	v, ok := argAt(args, narg)
	if !ok || v.IsNil() {
		return def, nil
	}
	return s.CheckString(args, narg)
}

// CheckBytes coerces 1-based argument narg to a fresh []byte copy (matching luaL_checklstring).
func (s *State) CheckBytes(args []Value, narg int) ([]byte, error) {
	v, ok := argAt(args, narg)
	if !ok {
		return nil, s.typeErrorWithVal(narg, "string", None())
	}
	if b, ok := s.ToBytes(v); ok {
		return b, nil
	}
	if v.IsNumber() {
		str, _ := FormatNumber(v)
		return []byte(str), nil
	}
	return nil, s.typeErrorWithVal(narg, "string", v)
}

// OptBytes returns def if 1-based argument narg is absent or nil, else CheckBytes(args, narg).
func (s *State) OptBytes(args []Value, narg int, def []byte) ([]byte, error) {
	v, ok := argAt(args, narg)
	if !ok || v.IsNil() {
		return def, nil
	}
	return s.CheckBytes(args, narg)
}

// CheckNumber coerces 1-based argument narg to float64 (matching luaL_checknumber).
func (s *State) CheckNumber(args []Value, narg int) (float64, error) {
	v, ok := argAt(args, narg)
	if !ok {
		return 0, s.typeErrorWithVal(narg, "number", None())
	}
	if f, ok := s.ToNumber(v); ok {
		return f, nil
	}
	return 0, s.typeErrorWithVal(narg, "number", v)
}

// OptNumber returns def if 1-based argument narg is absent or nil, else CheckNumber(args, narg).
func (s *State) OptNumber(args []Value, narg int, def float64) (float64, error) {
	v, ok := argAt(args, narg)
	if !ok || v.IsNil() {
		return def, nil
	}
	return s.CheckNumber(args, narg)
}

// CheckInt coerces 1-based argument narg to int64 (matching luaL_checkinteger).
func (s *State) CheckInt(args []Value, narg int) (int64, error) {
	v, ok := argAt(args, narg)
	if !ok {
		return 0, s.typeErrorWithVal(narg, "number", None())
	}
	if i, ok := s.ToInteger(v); ok {
		return i, nil
	}
	if v.IsNumber() {
		return 0, s.ArgError(narg, "number has no integer representation")
	}
	return 0, s.typeErrorWithVal(narg, "number", v)
}

// OptInt returns def if 1-based argument narg is absent or nil, else CheckInt(args, narg).
func (s *State) OptInt(args []Value, narg int, def int64) (int64, error) {
	v, ok := argAt(args, narg)
	if !ok || v.IsNil() {
		return def, nil
	}
	return s.CheckInt(args, narg)
}

// CheckOption checks that 1-based argument narg is a string matching one of opts and returns
// its 0-based index (matching PUC-Rio luaL_checkoption). When def != "", an absent or nil
// argument defaults to def.
func (s *State) CheckOption(args []Value, narg int, def string, opts []string) (int, error) {
	var (
		name string
		err  error
	)
	if def != "" {
		name, err = s.OptString(args, narg, def)
	} else {
		name, err = s.CheckString(args, narg)
	}
	if err != nil {
		return -1, err
	}
	for i, opt := range opts {
		if opt == name {
			return i, nil
		}
	}
	return -1, s.ArgError(narg, fmt.Sprintf("invalid option '%s'", name))
}

// FileHandleMetatable is the standard Lua 5.5 registry metatable name for io file handles (LUA_FILEHANDLE).
const FileHandleMetatable = "FILE*"

// FileResult builds a standard Lua 5.5 file-operation return tuple (matching luaL_fileresult):
// returns [true] when err == nil, or [nil, msg, errno] when err != nil.
func (s *State) FileResult(err error, filename string) ([]Value, error) {
	res := s.vm.FileResult(err, filename)
	if cerr := s.vm.ConsumeMemErr(); cerr != nil {
		return nil, s.wrapError(cerr, ErrMem)
	}
	return res, nil
}

// ExecResult builds a standard Lua 5.5 process-execution return tuple (matching luaL_execresult).
func (s *State) ExecResult(err error) ([]Value, error) {
	res := s.vm.ExecResult(err)
	if cerr := s.vm.ConsumeMemErr(); cerr != nil {
		return nil, s.wrapError(cerr, ErrMem)
	}
	return res, nil
}

// GSub returns a new Lua string Value with all literal occurrences of pat in src replaced by repl
// (matching PUC-Rio luaL_gsub).
func (s *State) GSub(src, pat, repl string) (Value, error) {
	if pat == "" {
		return s.String(src)
	}
	return s.String(strings.ReplaceAll(src, pat, repl))
}
