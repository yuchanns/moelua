package vm

import "testing"

func NewTestState() *State {
	s, err := NewStateWithLibs(LibAll, false, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

func NewTestStateNoEnv() *State {
	s, err := NewStateWithLibs(LibAll, true, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

func GetGlobalRaw(s *State, name string) Value {
	env := s.GlobalEnv()
	if env == nil {
		return NilValue()
	}
	ls, ok := s.LookupString(name)
	if !ok {
		return NilValue()
	}
	return env.RawGetStr(s, ls)
}

func MustNoErr(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatal(err)
	}
}
