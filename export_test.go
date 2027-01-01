package moelua

import (
	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/vm"
)

// Test-only white-box helpers for external package moelua_test assertions that inspect
// internal Arena/GC/compiler invariants without exposing Raw() in the public API.

func ArenaStatsForTest(s *State) vm.ArenaStats {
	if !s.ready() {
		return vm.ArenaStats{}
	}
	return s.vm.ArenaStats()
}

func IsLiveForTest(s *State, v Value) bool {
	if !s.ready() {
		return false
	}
	return s.vm.IsLive(v)
}

func SetCompilerForTest(s *State, fn func(name, src string) (*bytecode.Proto, error)) {
	if s.ready() {
		s.vm.SetCompiler(fn)
	}
}

func GetLocalCrossStateForTest(s *State, th *Thread, level, n int) (string, Value, bool, error) {
	if !s.ready() {
		return "", vm.NilValue(), false, ErrStateClosed
	}
	var raw *vm.Thread
	if th != nil {
		raw = th.raw
	}
	return s.vm.GetLocal(raw, level, n)
}
