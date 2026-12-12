package vm

import (
	"slices"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// nativeRegistry owns the descriptors referenced by State-local noscan Values.
// Snapshot clones preserve indices while copying descriptors and allocation tables.
type nativeRegistry struct {
	entries []*NativeFunc
	byFunc  map[*NativeFunc]uint32
	sqrtIdx uint32
	absIdx  uint32
}

// allocStaticNative preserves the original address of a shared builtin as
// an alias while each State owns its copy.
func (s *State) allocStaticNative(nf *NativeFunc) Value {
	if idx, ok := s.natives.byFunc[nf]; ok {
		return staticNativeValue(idx)
	}
	descriptor := *nf
	descriptor.upvals = slices.Clone(nf.upvals)
	return s.registerNative(&descriptor, nf)
}

func (s *State) registerNative(nf, alias *NativeFunc) Value {
	r := &s.natives
	if s.memExceeded {
		return NilValue()
	}
	if s.memLimit > 0 {
		count := 1
		if len(r.entries) == 0 {
			count++ // Index zero is reserved.
		}
		growth := arena.GrowthBytes(r.entries, count) + int64(count)*int64(unsafe.Sizeof(*nf)) + mapEntryBytes(r.byFunc)
		if alias != nil {
			growth += mapEntryBytes(r.byFunc)
		}
		if s.checkMem(growth, nf.upvals...) != nil {
			s.memExceeded = true
			return NilValue()
		}
	}
	if len(r.entries) == 0 {
		r.entries = []*NativeFunc{nil}
		r.byFunc = make(map[*NativeFunc]uint32)
	}
	idx := uint32(len(r.entries))
	r.entries = arena.Append(r.entries, nf)
	r.byFunc[nf] = idx
	if alias != nil {
		r.byFunc[alias] = idx
	}
	switch nf.Intrinsic {
	case intrMathSqrt:
		if r.sqrtIdx == 0 {
			r.sqrtIdx = idx
		}
	case intrMathAbs:
		if r.absIdx == 0 {
			r.absIdx = idx
		}
	}
	return staticNativeValue(idx)
}

func (r *nativeRegistry) descriptor(src *nativeRegistry, nf *NativeFunc) *NativeFunc {
	if nf == nil {
		return nil
	}
	return r.entries[src.byFunc[nf]]
}

func (r *nativeRegistry) clone() nativeRegistry {
	cloned := nativeRegistry{
		entries: make([]*NativeFunc, len(r.entries)),
		byFunc:  make(map[*NativeFunc]uint32, len(r.byFunc)),
		sqrtIdx: r.sqrtIdx,
		absIdx:  r.absIdx,
	}
	// Keep the original registrations, replacing the source State's descriptors.
	for nf, idx := range r.byFunc {
		if nf != r.entries[idx] {
			cloned.byFunc[nf] = idx
		}
	}
	// One allocation gives the snapshot descriptors stable addresses.
	descriptors := make([]NativeFunc, len(r.entries))
	for idx := 1; idx < len(r.entries); idx++ {
		nf := r.entries[idx]
		descriptors[idx] = *nf
		descriptors[idx].upvals = slices.Clone(nf.upvals)
		cloned.entries[idx] = &descriptors[idx]
		cloned.byFunc[&descriptors[idx]] = uint32(idx)
	}
	return cloned
}
