package arena

import "github.com/yuchanns/moelua/internal/profiling"

// SetProfileSource attaches the owning VM without changing allocator behavior.
func (a *Arena) SetProfileSource(source profiling.StackSource) { a.profile.Source = source }

// ProfileClone accounts for copied live slots as clone allocations. Immutable
// template storage is retained only by its original Arena, not counted per clone.
func (a *Arena) ProfileClone() {
	if profiling.CurrentMemory.Load() == nil {
		return
	}
	stack := []profiling.Frame{{Function: "[Lua template clone]"}}
	for pid := 1; pid < len(a.pageMeta); pid++ {
		m := &a.pageMeta[pid]
		if !m.active {
			continue
		}
		for off := uint32(0); off < uint32(m.bumpOff); off += uint32(classWords[m.class]) {
			ref := makePageRef(uint32(pid), uint16(off))
			if a.IsLive(ref) {
				a.profile.Alloc(uint32(ref), int64(classSizes[m.class]), stack)
			}
		}
	}
	for idx := 1; idx < len(a.largeSpans); idx++ {
		if buf := a.largeSpans[idx]; buf != nil {
			a.profile.Alloc(uint32(makeLargeRef(uint32(idx))), int64(len(buf)), stack)
		}
	}
}
