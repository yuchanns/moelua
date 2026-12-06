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

// ErrorKindOf classifies err into a Lua 5.5.1 ErrorKind.
func ErrorKindOf(err error) ErrorKind {
	if err == nil {
		return ErrOK
	}
	if le, ok := errors.AsType[*LuaError](err); ok {
		return le.Kind
	}
	if vle, ok := errors.AsType[*vm.LuaError](err); ok {
		return ErrorKind(vle.ErrorKind())
	}
	if vm.IsYieldError(err) || errors.Is(err, ErrHookYield) {
		return ErrYield
	}
	if vm.IsMemoryError(err) {
		return ErrMem
	}
	return ErrRun
}

// ErrorValue extracts the underlying Lua error Value from err, if err carries one.
func ErrorValue(err error) (Value, bool) {
	if err == nil {
		return Nil(), false
	}
	if le, ok := errors.AsType[*LuaError](err); ok {
		if !le.Value.IsNone() {
			return le.Value, true
		}
		return Nil(), false
	}
	if vle, ok := errors.AsType[*vm.LuaError](err); ok {
		return vle.Val, true
	}
	return Nil(), false
}

// IsMemoryError reports whether err represents a Lua memory-allocation failure (ErrMem).
func IsMemoryError(err error) bool {
	return ErrorKindOf(err) == ErrMem
}

// IsSyntaxError reports whether err represents a Lua compilation or binary-load syntax error (ErrSyntax).
func IsSyntaxError(err error) bool {
	return ErrorKindOf(err) == ErrSyntax
}

// IsContextError reports whether err was caused by context cancellation or deadline expiration.
func IsContextError(err error) bool {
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

func (s *State) wrapError(err error, defaultKind ErrorKind) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrStateClosed) || errors.Is(err, ErrInstructionLimit) ||
		errors.Is(err, ErrHookYield) || vm.IsYieldError(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, ok := errors.AsType[*LuaError](err); ok {
		return err
	}
	if vle, ok := errors.AsType[*vm.LuaError](err); ok {
		kind := ErrorKind(vle.ErrorKind())
		if kind == ErrRun && defaultKind != ErrRun && defaultKind != ErrOK {
			kind = defaultKind
		}
		msg := vle.Error()
		if s.ready() && (msg == "" || vle.Val.IsString()) {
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
	if kind == ErrOK {
		kind = ErrRun
	}
	if vm.IsMemoryError(err) {
		kind = ErrMem
	}
	msg := err.Error()
	val := None()
	if s.ready() && kind != ErrMem {
		if ls, ierr := s.vm.TryIntern(msg); ierr == nil {
			val = vm.StringValue(ls)
		}
	} else if s.ready() && kind == ErrMem {
		val = s.vm.MemErrorValue()
	}
	return &LuaError{
		Kind:    kind,
		Value:   val,
		Message: msg,
		Cause:   err,
	}
}

func (s *State) notifyPanicIfUnprotected(err error) {
	if err == nil || !s.ready() || s.atPanic == nil {
		return
	}
	if errors.Is(err, ErrStateClosed) || errors.Is(err, ErrInstructionLimit) ||
		errors.Is(err, ErrHookYield) || vm.IsYieldError(err) ||
		IsContextError(err) {
		return
	}
	if !s.vm.HasProtectedFrame(nil) {
		s.atPanic(s, err)
	}
}

// RaiseError creates a Lua runtime error with message msg (analogous to lua_error with a string).
// Return the resulting error from a GoFunc to raise it in Lua.
func (s *State) RaiseError(msg string) error {
	if !s.ready() {
		return ErrStateClosed
	}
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
	if !s.ready() {
		return ErrStateClosed
	}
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
// (analogous to luaL_where). Returns "" if level has no Lua frame or s is closed.
func (s *State) Where(level int) string {
	if !s.ready() {
		return ""
	}
	return s.vm.Where(level)
}

// Errorf formats a Lua runtime error prefixed with Where(1) using Lua PushFString specifiers
// when applicable or standard Go fmt.Sprintf (analogous to luaL_error).
func (s *State) Errorf(format string, args ...any) error {
	if !s.ready() {
		return ErrStateClosed
	}
	msg := fmt.Sprintf(format, args...)
	if where := s.vm.Where(1); where != "" {
		msg = where + msg
	}
	return s.RaiseError(msg)
}

// ArgError formats a standard Lua 5.5 bad-argument error for 1-based argument narg
// (analogous to luaL_argerror), resolving the active function/method name automatically.
func (s *State) ArgError(narg int, extraMsg string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.wrapError(s.vm.ArgError(narg, extraMsg), ErrRun)
}

// TypeError formats a standard Lua 5.5 argument type-mismatch error for 1-based argument narg
// (analogous to luaL_typeerror), inspecting the active native call frame's argument list.
func (s *State) TypeError(narg int, tname string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	got := None()
	if activeArgs := s.vm.ActiveNativeArgs(); narg >= 1 && narg <= len(activeArgs) {
		got = activeArgs[narg-1]
	}
	return s.wrapError(s.vm.TypeError(narg, tname, got), ErrRun)
}

func (s *State) typeErrorWithVal(narg int, tname string, got Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.wrapError(s.vm.TypeError(narg, tname, got), ErrRun)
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

func argAt(args []Value, narg int) Value {
	if narg < 1 || narg > len(args) {
		return None()
	}
	return args[narg-1]
}

// CheckAny verifies that 1-based argument narg is present (even if nil), matching luaL_checkany.
func (s *State) CheckAny(args []Value, narg int) (Value, error) {
	if !s.ready() {
		return Nil(), ErrStateClosed
	}
	if narg < 1 || narg > len(args) {
		return Nil(), s.ArgError(narg, "value expected")
	}
	return args[narg-1], nil
}

// CheckType verifies that 1-based argument narg has exact Lua type expected (luaL_checktype).
func (s *State) CheckType(args []Value, narg int, expected ValueType) (Value, error) {
	if !s.ready() {
		return Nil(), ErrStateClosed
	}
	v := argAt(args, narg)
	if v.Type() != expected {
		return Nil(), s.typeErrorWithVal(narg, s.TypeName(expected), v)
	}
	return v, nil
}

// CheckString validates that 1-based argument narg is a string or number convertible to string
// and returns its Go string copy (matching luaL_checklstring).
func (s *State) CheckString(args []Value, narg int) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	v := argAt(args, narg)
	if v.IsString() {
		return strings.Clone(s.vm.AsString(v).Str()), nil
	}
	if v.IsNumber() {
		return s.FormatValue(v), nil
	}
	return "", s.typeErrorWithVal(narg, "string", v)
}

// OptString returns CheckString(args, narg), or def if argument narg is absent or nil (luaL_optlstring).
func (s *State) OptString(args []Value, narg int, def string) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	v := argAt(args, narg)
	if v.IsNone() || v.IsNil() {
		return def, nil
	}
	return s.CheckString(args, narg)
}

// CheckBytes validates that 1-based argument narg is a string or number and returns a fresh []byte copy.
func (s *State) CheckBytes(args []Value, narg int) ([]byte, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	v := argAt(args, narg)
	if v.IsString() {
		str := s.vm.AsString(v).Str()
		out := make([]byte, len(str))
		copy(out, str)
		return out, nil
	}
	if v.IsNumber() {
		return []byte(s.FormatValue(v)), nil
	}
	return nil, s.typeErrorWithVal(narg, "string", v)
}

// OptBytes returns CheckBytes(args, narg), or def if argument narg is absent or nil.
func (s *State) OptBytes(args []Value, narg int, def []byte) ([]byte, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	v := argAt(args, narg)
	if v.IsNone() || v.IsNil() {
		return def, nil
	}
	return s.CheckBytes(args, narg)
}

// CheckNumber validates that 1-based argument narg is a number or numeric string (luaL_checknumber).
func (s *State) CheckNumber(args []Value, narg int) (float64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	v := argAt(args, narg)
	if n, ok := s.ToNumber(v); ok {
		return n, nil
	}
	return 0, s.typeErrorWithVal(narg, "number", v)
}

// OptNumber returns CheckNumber(args, narg), or def if argument narg is absent or nil (luaL_optnumber).
func (s *State) OptNumber(args []Value, narg int, def float64) (float64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	v := argAt(args, narg)
	if v.IsNone() || v.IsNil() {
		return def, nil
	}
	return s.CheckNumber(args, narg)
}

// CheckInt validates that 1-based argument narg has an exact integer representation (luaL_checkinteger).
func (s *State) CheckInt(args []Value, narg int) (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	v := argAt(args, narg)
	if i, ok := s.ToInteger(v); ok {
		return i, nil
	}
	if v.IsNumber() || s.CanCoerceNumber(v) {
		return 0, s.ArgError(narg, "number has no integer representation")
	}
	return 0, s.typeErrorWithVal(narg, "number", v)
}

// OptInt returns CheckInt(args, narg), or def if argument narg is absent or nil (luaL_optinteger).
func (s *State) OptInt(args []Value, narg int, def int64) (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	v := argAt(args, narg)
	if v.IsNone() || v.IsNil() {
		return def, nil
	}
	return s.CheckInt(args, narg)
}

// CheckOption checks that 1-based argument narg is a string matching one of opts and returns its
// 0-based index (matching luaL_checkoption). When def != "" and narg is absent/nil, def is matched.
func (s *State) CheckOption(args []Value, narg int, def string, opts []string) (int, error) {
	if !s.ready() {
		return -1, ErrStateClosed
	}
	var name string
	var err error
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

// FileResult builds a standard Lua 5.5 file-operation return tuple (luaL_fileresult):
// [true] when err == nil, or [nil, message, errno] when err != nil.
func (s *State) FileResult(err error, filename string) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	res := s.vm.FileResult(err, filename)
	if merr := s.vm.ConsumeMemErr(); merr != nil {
		return nil, s.wrapError(merr, ErrMem)
	}
	return res, nil
}

// ExecResult builds a standard Lua 5.5 process-execution return tuple (luaL_execresult).
func (s *State) ExecResult(err error) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	res := s.vm.ExecResult(err)
	if merr := s.vm.ConsumeMemErr(); merr != nil {
		return nil, s.wrapError(merr, ErrMem)
	}
	return res, nil
}

// GSub replaces all literal occurrences of pat in src with repl and interns the result
// as a Lua string Value (matching PUC-Rio luaL_gsub).
func (s *State) GSub(src, pat, repl string) (Value, error) {
	if !s.ready() {
		return Nil(), ErrStateClosed
	}
	if pat == "" {
		return s.TryString(src)
	}
	return s.TryString(strings.ReplaceAll(src, pat, repl))
}
