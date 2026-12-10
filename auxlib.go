package moelua

import (
	"strings"
	"syscall"

	"github.com/yuchanns/moelua/vm"
)

// Lua 5.5.1 auxiliary library constants matching lauxlib.h.
const (
	// FileHandleMetatable is the registry metatable name for standard io file handles (LUA_FILEHANDLE).
	FileHandleMetatable = vm.FileHandleMetatable
	// RefNil is the reference sentinel returned by Table.Ref(Nil()) (LUA_REFNIL).
	RefNil = vm.RefNil
	// NoRef is the invalid-reference sentinel ignored by Table.Unref (LUA_NOREF).
	NoRef = vm.NoRef
)

// Where returns the "short_src:line: " prefix for the Lua frame at level (0 = current frame,
// 1 = immediate caller), or "" if that frame is not a Lua frame with line info (matching luaL_where).
func (s *State) Where(level int) string { return s.vm.Where(level) }

// Errorf formats a Lua runtime error prefixed with Where(1) (matching luaL_error).
func (s *State) Errorf(format string, args ...any) error {
	return s.notifyPanic(s.vm.Errorf(format, args...))
}

// RaiseError raises a string error without adding a Where prefix (matching lua_pushstring + lua_error).
func (s *State) RaiseError(msg string) error { return s.notifyPanic(s.vm.RaiseError(msg)) }

// RaiseValue raises an arbitrary Lua Value as a runtime error (matching lua_error).
func (s *State) RaiseValue(val Value) error { return s.notifyPanic(s.vm.RaiseValue(val)) }

// ArgError formats a Lua 5.5.1 bad-argument error, resolving the callee name from the active
// call frame (including extraArgs, ":method" self adjustment, tail call, and global lookup),
// matching lauxlib.c:luaL_argerror.
func (s *State) ArgError(narg int, extraMsg string) error {
	return s.notifyPanic(s.vm.ArgError(narg, extraMsg))
}

// TypeError raises a Lua 5.5.1 type mismatch error for 1-based argument narg in args
// (matching lauxlib.c:luaL_typeerror).
func (s *State) TypeError(args []Value, narg int, tname string) error {
	return s.notifyPanic(s.vm.TypeError(args, narg, tname))
}

// ArgCheck raises ArgError(narg, extraMsg) when cond is false (matching luaL_argcheck).
func (s *State) ArgCheck(cond bool, narg int, extraMsg string) error {
	return s.notifyPanic(s.vm.ArgCheck(cond, narg, extraMsg))
}

// ArgExpected raises TypeError(args, narg, tname) when cond is false (matching luaL_argexpected).
func (s *State) ArgExpected(cond bool, args []Value, narg int, tname string) error {
	return s.notifyPanic(s.vm.ArgExpected(cond, args, narg, tname))
}

// CheckAny verifies that 1-based argument narg is present (even if nil) and returns it
// (matching luaL_checkany).
func (s *State) CheckAny(args []Value, narg int) (Value, error) {
	if err := s.vm.CheckAny(args, narg); err != nil {
		return vm.NilValue(), s.notifyPanic(err)
	}
	return args[narg-1], nil
}

// CheckType verifies that 1-based argument narg has exact Lua type want and returns it
// (matching luaL_checktype).
func (s *State) CheckType(args []Value, narg int, want ValueType) (Value, error) {
	if err := s.vm.CheckType(args, narg, want); err != nil {
		return vm.NilValue(), s.notifyPanic(err)
	}
	return args[narg-1], nil
}

// CheckString validates 1-based argument narg as a Lua string or number and returns a safe
// cloned Go string (matching luaL_checklstring).
func (s *State) CheckString(args []Value, narg int) (string, error) {
	str, err := s.vm.CheckString(args, narg)
	if err != nil {
		return "", s.notifyPanic(err)
	}
	return strings.Clone(str), nil
}

// OptString returns def if 1-based argument narg is missing or nil, otherwise CheckString
// (matching luaL_optlstring).
func (s *State) OptString(args []Value, narg int, def string) (string, error) {
	if narg < 1 || narg > len(args) || args[narg-1].IsNoneOrNil() {
		return def, nil
	}
	return s.CheckString(args, narg)
}

// CheckBytes validates 1-based argument narg as a Lua string or number and returns an owned byte slice.
func (s *State) CheckBytes(args []Value, narg int) ([]byte, error) {
	b, err := s.vm.CheckBytes(args, narg)
	return b, s.notifyPanic(err)
}

// OptBytes returns def if 1-based argument narg is missing or nil, otherwise CheckBytes.
func (s *State) OptBytes(args []Value, narg int, def []byte) ([]byte, error) {
	b, err := s.vm.OptBytes(args, narg, def)
	return b, s.notifyPanic(err)
}

// CheckNumber validates 1-based argument narg as a Lua number (including numeric strings),
// matching luaL_checknumber.
func (s *State) CheckNumber(args []Value, narg int) (float64, error) {
	n, err := s.vm.CheckNumber(args, narg)
	return n, s.notifyPanic(err)
}

// OptNumber returns def if 1-based argument narg is missing or nil, otherwise CheckNumber
// (matching luaL_optnumber).
func (s *State) OptNumber(args []Value, narg int, def float64) (float64, error) {
	n, err := s.vm.OptNumber(args, narg, def)
	return n, s.notifyPanic(err)
}

// CheckInt validates 1-based argument narg as an exact Lua integer (including integer floats
// and integer strings), matching luaL_checkinteger.
func (s *State) CheckInt(args []Value, narg int) (int64, error) {
	i, err := s.vm.CheckInt(args, narg)
	return i, s.notifyPanic(err)
}

// OptInt returns def if 1-based argument narg is missing or nil, otherwise CheckInt
// (matching luaL_optinteger).
func (s *State) OptInt(args []Value, narg int, def int64) (int64, error) {
	i, err := s.vm.OptInt(args, narg, def)
	return i, s.notifyPanic(err)
}

// CheckOption validates 1-based argument narg against opts and returns its 0-based index
// (matching lauxlib.c:luaL_checkoption). Pass def == "" when the argument is required.
func (s *State) CheckOption(args []Value, narg int, def string, opts []string) (int, error) {
	idx, err := s.vm.CheckOption(args, narg, def, opts)
	return idx, s.notifyPanic(err)
}

// GSub replaces all literal occurrences of pat in src with repl and returns a Lua string Value
// (matching lauxlib.c:luaL_gsub).
func (s *State) GSub(src, pat, repl string) (Value, error) {
	v, err := s.vm.GSub(src, pat, repl)
	return v, s.notifyPanic(err)
}

// FileResult returns Lua 5.5.1 standard I/O results: [true] on success, or
// [nil, "fname: strerror", errno] / [nil, "strerror", errno] on failure
// (matching lauxlib.c:luaL_fileresult).
func (s *State) FileResult(ok bool, err error, fname string) ([]Value, error) {
	res, ferr := s.vm.FileResult(ok, err, fname)
	return res, s.notifyPanic(ferr)
}

// ExecResult formats a child-process exit status matching lauxlib.c:luaL_execresult:
// [true, "exit", 0], [nil, "exit"|"signal", code], or FileResult on launch errno.
func (s *State) ExecResult(err error) ([]Value, error) {
	res, eerr := s.vm.ExecResult(err)
	return res, s.notifyPanic(eerr)
}

// FormatErrno formats a POSIX errno matching C strerror() capitalization.
func FormatErrno(errno syscall.Errno) string { return vm.FormatErrno(errno) }
