package moelua

import (
	"fmt"

	"github.com/yuchanns/moelua/vm"
)

// FileHandleMetatable is the registry metatable name for standard io file handles (matching LUA_FILEHANDLE).
const FileHandleMetatable = "FILE*"

// Reference sentinels matching PUC-Rio Lua 5.5 lauxlib.h (LUA_REFNIL / LUA_NOREF).
const (
	RefNil = -1
	NoRef  = -2
)

func argAt(args []Value, arg int) Value {
	if arg < 1 || arg > len(args) {
		return vm.NoneValue()
	}
	return args[arg-1]
}

// RaiseError wraps an arbitrary Lua error object in a *LuaError (matching lua_error).
// It allocates no Lua strings and succeeds even under tight memory limits.
func (s *State) RaiseError(v Value) error {
	if v.IsNone() {
		v = vm.NilValue()
	}
	return &LuaError{Val: v, Kind: ErrRun}
}

// Errorf formats an error message using Lua's PushFString specifiers, prepends Where(1),
// and returns a *LuaError (matching luaL_error).
func (s *State) Errorf(format string, args ...any) error {
	where := s.vm.Where(1)
	if where == "" {
		v, err := s.vm.PushFString(format, args...)
		if err != nil {
			return err
		}
		return &LuaError{Val: v, Kind: ErrRun}
	}
	v, err := s.vm.PushFString(format, args...)
	if err != nil {
		return err
	}
	msg, err := s.vm.PushFString("%s%s", where, v)
	if err != nil {
		return err
	}
	return &LuaError{Val: msg, Kind: ErrRun}
}

// ArgError returns a *LuaError formatted according to PUC-Rio luaL_argerror.
func (s *State) ArgError(arg int, extramsg string) error {
	body := s.vm.FormatArgError(arg, extramsg)
	where := s.vm.Where(1)
	v, err := s.vm.PushFString("%s%s", where, body)
	if err != nil {
		return err
	}
	return &LuaError{Val: v, Kind: ErrRun}
}

// TypeError returns a *LuaError formatted according to PUC-Rio luaL_typeerror.
func (s *State) TypeError(arg int, v Value, tname string) error {
	got := s.vm.ObjTypeName(v)
	return s.ArgError(arg, fmt.Sprintf("%s expected, got %s", tname, got))
}

// ArgCheck returns nil if cond is true, or ArgError(arg, extramsg) otherwise
// (matching luaL_argcheck).
func (s *State) ArgCheck(cond bool, arg int, extramsg string) error {
	if cond {
		return nil
	}
	return s.ArgError(arg, extramsg)
}

// ArgExpected returns nil if cond is true, or a type error naming tname otherwise
// (matching luaL_argexpected).
func (s *State) ArgExpected(cond bool, arg int, v Value, tname string) error {
	if cond {
		return nil
	}
	return s.TypeError(arg, v, tname)
}

// CheckAny verifies that 1-based argument arg is present (even if nil), matching luaL_checkany.
func (s *State) CheckAny(args []Value, arg int) (Value, error) {
	v := argAt(args, arg)
	if v.IsNone() {
		return vm.NilValue(), s.ArgError(arg, "value expected")
	}
	return v, nil
}

// CheckType verifies that 1-based argument arg has Lua type typ (matching luaL_checktype).
func (s *State) CheckType(args []Value, arg int, typ ValueType) (Value, error) {
	v := argAt(args, arg)
	if v.Type() != typ {
		return vm.NilValue(), s.TypeError(arg, v, typ.String())
	}
	return v, nil
}

// CheckNumber checks that 1-based argument arg is a number (or numeric string) and returns it
// as float64 (matching luaL_checknumber).
func (s *State) CheckNumber(args []Value, arg int) (float64, error) {
	v := argAt(args, arg)
	n, ok, err := s.vm.CoerceFloatCancel(v)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, s.TypeError(arg, v, "number")
	}
	return n, nil
}

// OptNumber returns def if 1-based argument arg is absent or nil; otherwise behaves like
// CheckNumber (matching luaL_optnumber).
func (s *State) OptNumber(args []Value, arg int, def float64) (float64, error) {
	v := argAt(args, arg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckNumber(args, arg)
}

// CheckInt checks that 1-based argument arg is an integer (or exact integer float/string)
// and returns it as int64 (matching luaL_checkinteger). Non-integer numbers such as 3.5 or
// "3.5" fail with "number has no integer representation".
func (s *State) CheckInt(args []Value, arg int) (int64, error) {
	v := argAt(args, arg)
	n, ok, nonInt, err := s.vm.CoerceIntKind(v)
	if err != nil {
		return 0, err
	}
	if !ok {
		if nonInt {
			return 0, s.ArgError(arg, "number has no integer representation")
		}
		return 0, s.TypeError(arg, v, "number")
	}
	return n, nil
}

// OptInt returns def if 1-based argument arg is absent or nil; otherwise behaves like
// CheckInt (matching luaL_optinteger).
func (s *State) OptInt(args []Value, arg int, def int64) (int64, error) {
	v := argAt(args, arg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckInt(args, arg)
}

// CheckString checks that 1-based argument arg is a string (or number coercible to string)
// and returns a cloned Go string (matching luaL_checklstring).
func (s *State) CheckString(args []Value, arg int) (string, error) {
	v := argAt(args, arg)
	str, ok := s.vm.CoerceString(v)
	if !ok {
		return "", s.TypeError(arg, v, "string")
	}
	return str, nil
}

// OptString returns def if 1-based argument arg is absent or nil; otherwise behaves like
// CheckString (matching luaL_optlstring).
func (s *State) OptString(args []Value, arg int, def string) (string, error) {
	v := argAt(args, arg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckString(args, arg)
}

// CheckBytes checks that 1-based argument arg is a string (or number coercible to string)
// and returns a copied byte slice (matching luaL_checklstring).
func (s *State) CheckBytes(args []Value, arg int) ([]byte, error) {
	str, err := s.CheckString(args, arg)
	if err != nil {
		return nil, err
	}
	return []byte(str), nil
}

// OptBytes returns def if 1-based argument arg is absent or nil; otherwise behaves like
// CheckBytes (matching luaL_optlstring).
func (s *State) OptBytes(args []Value, arg int, def []byte) ([]byte, error) {
	v := argAt(args, arg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckBytes(args, arg)
}

// CheckOption checks that 1-based argument arg is a string matching an entry in list and
// returns its 0-based index (matching luaL_checkoption). When def is non-empty, absent or
// nil arguments default to def.
func (s *State) CheckOption(args []Value, arg int, def string, list []string) (int, error) {
	var name string
	var err error
	if def != "" {
		name, err = s.OptString(args, arg, def)
	} else {
		name, err = s.CheckString(args, arg)
	}
	if err != nil {
		return -1, err
	}
	for i, opt := range list {
		if opt == name {
			return i, nil
		}
	}
	return -1, s.ArgError(arg, fmt.Sprintf("invalid option '%s'", name))
}

// FileResult converts a Go OS/file error into the standard Lua 5.5 (true) or
// (nil, msg, errno) return tuple (matching luaL_fileresult).
func (s *State) FileResult(err error, fname string) []Value {
	return s.vm.FileResult(err, fname)
}

// ExecResult converts a Go process execution error into the standard Lua 5.5
// (true/nil, "exit"/"signal", code) return tuple (matching luaL_execresult).
func (s *State) ExecResult(err error) []Value {
	return s.vm.ExecResult(err)
}

// GSub replaces every literal occurrence of pat in src with rep and returns the
// resulting Lua string Value (matching luaL_gsub).
func (s *State) GSub(src, pat, rep string) (Value, error) {
	return s.vm.GSub(src, pat, rep)
}
