package moelua

import (
	"errors"

	"github.com/yuchanns/moelua/internal/bytecode"
	"github.com/yuchanns/moelua/internal/compiler"
	"github.com/yuchanns/moelua/internal/vm"
)

// Test-only white-box helpers for external package moelua_test assertions that inspect
// internal Arena/GC/compiler/bytecode invariants without exposing Raw() in the public API.

const PFFixedForTest = bytecode.PFFixed

func IsCStackOverflowForTest(err error) bool {
	return errors.Is(err, compiler.ErrCStackOverflow)
}

func IsSyntaxErrorForTest(err error) bool {
	var se *compiler.SyntaxError
	return errors.As(err, &se)
}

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
