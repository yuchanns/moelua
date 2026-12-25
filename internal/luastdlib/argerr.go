package luastdlib

import "fmt"

// ArgErrorKind classifies a structured Lua argument error returned by internal/luastdlib
// helpers so package vm can format it through State.ArgError / State.TypeError with full
// callee name, method self-adjustment, extraargs, and mt.__name resolution.
type ArgErrorKind uint8

const (
	ArgErrMsg  ArgErrorKind = iota // luaL_argerror(L, Arg, Msg)
	ArgErrType                     // luaL_typeerror(L, Arg, Msg)
)

// ArgError represents a 1-based Lua argument validation error from a pure-Go stdlib helper.
type ArgError struct {
	Arg  int
	Kind ArgErrorKind
	Msg  string
}

func (e *ArgError) Error() string {
	if e.Kind == ArgErrType {
		return fmt.Sprintf("bad argument #%d (%s expected)", e.Arg, e.Msg)
	}
	return e.Msg
}
