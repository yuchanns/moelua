package vm

import (
	"maps"
	"slices"
)

// nativeRegistry owns immutable descriptors referenced by State-local noscan Values.
// Frozen template registries are shared read-only across cloned States and detach
// copy-on-write if a State registers additional static builtins after cloning.
type nativeRegistry struct {
	entries []*NativeFunc
	byFunc  map[*NativeFunc]uint32
	sqrtIdx uint32
	absIdx  uint32
	shared  bool
}

func (r *nativeRegistry) register(nf *NativeFunc) uint32 {
	if idx, ok := r.byFunc[nf]; ok {
		return idx
	}
	if r.shared {
		r.entries = slices.Clone(r.entries)
		r.byFunc = maps.Clone(r.byFunc)
		r.shared = false
	}
	if len(r.entries) == 0 {
		r.entries = []*NativeFunc{nil}
		r.byFunc = make(map[*NativeFunc]uint32)
	}
	descriptor := *nf
	descriptor.upvals = slices.Clone(nf.upvals)
	idx := uint32(len(r.entries))
	r.entries = append(r.entries, &descriptor)
	r.byFunc[nf] = idx
	r.byFunc[&descriptor] = idx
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
	return idx
}

func (r *nativeRegistry) freeze() nativeRegistry {
	frozen := *r
	frozen.entries = slices.Clip(frozen.entries)
	frozen.shared = len(frozen.entries) > 0
	*r = nativeRegistry{}
	return frozen
}
