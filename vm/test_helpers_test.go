package vm

func newTestState() *State {
	s, err := NewStateWithLibs(LibAll, false, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

func newTestStateNoEnv() *State {
	s, err := NewStateWithLibs(LibAll, true, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

func getGlobalRaw(s *State, name string) Value {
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
