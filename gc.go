package moelua

import "github.com/yuchanns/moelua/vm"

// GCMode selects the Lua 5.5 garbage collector mode (matching LUA_GCINC / LUA_GCGEN).
type GCMode = vm.GCMode

const (
	GCIncremental  GCMode = vm.GCIncremental
	GCGenerational GCMode = vm.GCGenerational
)

// GCParam identifies a Lua 5.5 garbage collector tuning parameter (matching LUA_GCP*).
type GCParam = vm.GCParam

const (
	GCMinorMul   GCParam = vm.GCMinorMul
	GCMajorMinor GCParam = vm.GCMajorMinor
	GCMinorMajor GCParam = vm.GCMinorMajor
	GCPause      GCParam = vm.GCPause
	GCStepMul    GCParam = vm.GCStepMul
	GCStepSize   GCParam = vm.GCStepSize
)

// CollectGarbage executes a full deterministic Lua 5.5 garbage-collection cycle
// (matching lua_gc LUA_GCCOLLECT), including weak-table clearing and synchronous
// LIFO __gc finalizers.
func (s *State) CollectGarbage() error {
	return s.vm.GCCollect()
}

// GCStop stops automatic garbage collection (matching lua_gc LUA_GCSTOP).
func (s *State) GCStop() {
	s.vm.GCStop()
}

// GCRestart restarts automatic garbage collection (matching lua_gc LUA_GCRESTART).
func (s *State) GCRestart() {
	s.vm.GCRestart()
}

// GCIsRunning reports whether automatic garbage collection is active
// (matching lua_gc LUA_GCISRUNNING).
func (s *State) GCIsRunning() bool {
	return s.vm.GCIsRunning()
}

// GCCount returns current VM-accounted memory usage split into KiB and remainder
// bytes in [0, 1023] (matching lua_gc LUA_GCCOUNT and LUA_GCCOUNTB).
func (s *State) GCCount() (kb int, remBytes int) {
	return s.vm.GCCount()
}

// GCStep performs an incremental garbage-collection step of stepBytes bytes
// (0 uses the collector's default step), returning true if a collection cycle finished
// (matching lua_gc LUA_GCSTEP).
func (s *State) GCStep(stepBytes int64) (bool, error) {
	return s.vm.GCStep(stepBytes)
}

// GCMode returns the current garbage collection mode (incremental or generational).
func (s *State) GCMode() GCMode {
	return s.vm.GCMode()
}

// SetGCMode switches the garbage collection mode and returns the previous mode
// (matching lua_gc LUA_GCINC / LUA_GCGEN).
func (s *State) SetGCMode(mode GCMode) GCMode {
	return s.vm.SetGCMode(mode)
}

// GCParam returns the current value of GC parameter param, or -1 if invalid
// (matching lua_gc LUA_GCPARAM query).
func (s *State) GCParam(param GCParam) int {
	return s.vm.GCParam(param)
}

// SetGCParam sets GC parameter param to val (when val >= 0) and returns its previous
// value, or -1 if invalid or called inside a finalizer (matching lua_gc LUA_GCPARAM).
func (s *State) SetGCParam(param GCParam, val int) int {
	return s.vm.SetGCParam(param, val)
}
