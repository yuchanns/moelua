package vm

import (
	"maps"
	"reflect"
	"slices"
)

type staticNativeKey struct {
	name      string
	fnPC      uintptr
	fastFnPC  uintptr
	intrinsic uint8
	numUpvals uint8
}

func makeStaticNativeKey(nf *NativeFunc) (staticNativeKey, bool) {
	if nf == nil || nf.Collectable || len(nf.upvals) != 0 {
		return staticNativeKey{}, false
	}
	var fnPC, fastPC uintptr
	if nf.Fn != nil {
		fnPC = reflect.ValueOf(nf.Fn).Pointer()
	}
	if nf.FastFn != nil {
		fastPC = reflect.ValueOf(nf.FastFn).Pointer()
	}
	return staticNativeKey{
		name:      nf.Name,
		fnPC:      fnPC,
		fastFnPC:  fastPC,
		intrinsic: nf.Intrinsic,
		numUpvals: nf.NumUpvals,
	}, true
}

// nativeRegistry owns the descriptors referenced by State-local noscan Values.
// Snapshot clones preserve indices while copying descriptors and allocation tables.
type nativeRegistry struct {
	entries []*NativeFunc
	byFunc  map[*NativeFunc]uint32
	byKey   map[staticNativeKey]uint32
	sqrtIdx uint32
	absIdx  uint32
}

func (r *nativeRegistry) register(nf *NativeFunc) uint32 {
	if idx, ok := r.byFunc[nf]; ok {
		return idx
	}
	key, hasKey := makeStaticNativeKey(nf)
	if hasKey {
		if idx, ok := r.byKey[key]; ok {
			r.byFunc[nf] = idx
			return idx
		}
	}
	if len(r.entries) == 0 {
		r.entries = []*NativeFunc{nil}
		r.byFunc = make(map[*NativeFunc]uint32)
		r.byKey = make(map[staticNativeKey]uint32)
	}
	descriptor := *nf
	descriptor.upvals = slices.Clone(nf.upvals)
	idx := uint32(len(r.entries))
	r.entries = append(r.entries, &descriptor)
	r.byFunc[nf] = idx
	r.byFunc[&descriptor] = idx
	if hasKey {
		r.byKey[key] = idx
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
	return idx
}

func (r *nativeRegistry) descriptor(nf *NativeFunc) *NativeFunc {
	if nf == nil {
		return nil
	}
	return r.entries[r.byFunc[nf]]
}

func (r *nativeRegistry) clone() nativeRegistry {
	cloned := nativeRegistry{
		entries: make([]*NativeFunc, len(r.entries)),
		byFunc:  maps.Clone(r.byFunc),
		byKey:   maps.Clone(r.byKey),
		sqrtIdx: r.sqrtIdx,
		absIdx:  r.absIdx,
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
