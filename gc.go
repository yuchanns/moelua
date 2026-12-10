package moelua

import "github.com/yuchanns/moelua/vm"

// GCModeKind selects the Lua 5.5.1 garbage collector mode (LUA_GCINC / LUA_GCGEN).
type GCModeKind = vm.GCModeKind

const (
	GCModeIncremental  GCModeKind = vm.GCModeIncremental
	GCModeGenerational GCModeKind = vm.GCModeGenerational
)

// GCParamKind identifies a Lua 5.5.1 GC tuning parameter (LUA_GCP*).
type GCParamKind = vm.GCParamKind

const (
	GCParamMinorMul   GCParamKind = vm.GCParamMinorMul
	GCParamMajorMinor GCParamKind = vm.GCParamMajorMinor
	GCParamMinorMajor GCParamKind = vm.GCParamMinorMajor
	GCParamPause      GCParamKind = vm.GCParamPause
	GCParamStepMul    GCParamKind = vm.GCParamStepMul
	GCParamStepSize   GCParamKind = vm.GCParamStepSize
)

// GCCollect executes a full garbage collection cycle (matching lua_gc(L, LUA_GCCOLLECT)).
func (s *State) GCCollect() { s.vm.GCCollect() }

// GCStop stops automatic garbage collection (matching lua_gc(L, LUA_GCSTOP)).
func (s *State) GCStop() { s.vm.GCStop() }

// GCRestart restarts automatic garbage collection (matching lua_gc(L, LUA_GCRESTART)).
func (s *State) GCRestart() { s.vm.GCRestart() }

// GCCount returns Lua GC-managed memory as (kilobytes, remainderBytes in [0, 1023]),
// matching lua_gc(L, LUA_GCCOUNT) and lua_gc(L, LUA_GCCOUNTB).
func (s *State) GCCount() (kb int, remBytes int) { return s.vm.GCCount() }

// GCStep performs an incremental GC step of bytes (matching lua_gc(L, LUA_GCSTEP, bytes)).
func (s *State) GCStep(bytes int) bool { return s.vm.GCStep(bytes) }

// GCIsRunning reports whether automatic GC is running (matching lua_gc(L, LUA_GCISRUNNING)).
func (s *State) GCIsRunning() bool { return s.vm.GCIsRunning() }

// GCMode returns the currently active GC mode.
func (s *State) GCMode() GCModeKind { return s.vm.GCMode() }

// SetGCMode switches the GC mode and returns the previous mode (matching LUA_GCINC / LUA_GCGEN).
func (s *State) SetGCMode(mode GCModeKind) GCModeKind { return s.vm.SetGCMode(mode) }

// GCParam reads the current value of tuning parameter p (matching lua_gc(L, LUA_GCPARAM, p, -1)).
func (s *State) GCParam(p GCParamKind) int { return s.vm.GCParam(p) }

// SetGCParam updates tuning parameter p to val and returns its previous value
// (matching lua_gc(L, LUA_GCPARAM, p, val)).
func (s *State) SetGCParam(p GCParamKind, val int) int { return s.vm.SetGCParam(p, val) }
