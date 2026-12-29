package vm_test

import "github.com/yuchanns/moelua/vm"

func newTestState() *vm.State {
	s, err := vm.NewStateWithLibs(vm.LibAll, false, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

func newTestStateNoEnv() *vm.State {
	s, err := vm.NewStateWithLibs(vm.LibAll, true, 0, nil)
	if err != nil {
		panic(err)
	}
	return s
}

func getGlobalRaw(s *vm.State, name string) vm.Value {
	env := s.GlobalEnv()
	if env == nil {
		return vm.NilValue()
	}
	ls, ok := s.LookupString(name)
	if !ok {
		return vm.NilValue()
	}
	return env.RawGetStr(s, ls)
}
