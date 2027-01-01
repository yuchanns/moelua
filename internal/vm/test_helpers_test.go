package vm

import "testing"

func (tmpl *Template) Clone(noEnv bool, memLimit int64, memRes MemoryResource) (*State, error) {
	s, err := tmpl.CloneDetached(memLimit, memRes)
	if err != nil {
		return nil, err
	}
	if err := s.InitCloneEnv(noEnv); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func NewStateWithLibs(mask LibMask, noEnv bool, memLimit int64, memRes MemoryResource) (*State, error) {
	return getStdTemplate(mask).Clone(noEnv, memLimit, memRes)
}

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

func (s *State) SetJITSIMDEnabled(enabled bool) {
	if s.jit == nil {
		if !enabled {
			if s.memLimit > 0 && !s.mem.CanFit(jitStateHeaderBytes) {
				return
			}
			s.jit = &jitState{disableSIMD: true, metaBytes: jitStateHeaderBytes}
			s.mem.AdjustMetadata(jitStateHeaderBytes)
		}
		return
	}
	s.jit.disableSIMD = !enabled
}
