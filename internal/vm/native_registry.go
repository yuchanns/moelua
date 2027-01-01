package vm

import (
	"maps"
	"slices"
	"unsafe"
)

const (
	nativePtrBytes      = int64(unsafe.Sizeof((*NativeFunc)(nil)))
	goMapEntryMetaBytes = 32 // per-entry Go map bucket accounting unit
)

// nativeRegistry owns immutable descriptors referenced by State-local noscan Values.
// Frozen template registries are shared read-only across cloned States and detach
// copy-on-write if a State registers additional static builtins after cloning.
type nativeRegistry struct {
	entries        []*NativeFunc
	byFunc         map[*NativeFunc]uint32
	sqrtIdx        uint32
	absIdx         uint32
	ownedBytes     uint32 // exact State-owned metadata bytes (0 when shared with a Template)
	bufBoxCloseIdx uint16
	shared         bool
}

func (r *nativeRegistry) metaBytes() int64 {
	if r.shared {
		return 0
	}
	return int64(r.ownedBytes)
}

type nativeRegPlan struct {
	newCap   int
	newBytes int64
	delta    int64
}

// planRegister computes the growth plan for a descriptor already confirmed absent from byFunc.
func (r *nativeRegistry) planRegister() nativeRegPlan {
	oldBytes := r.metaBytes()
	needLen := len(r.entries) + 1
	if len(r.entries) == 0 {
		needLen = 2 // slot 0 sentinel + first entry
	}
	var newCap int
	switch {
	case len(r.entries) == 0:
		newCap = 8
	case r.shared:
		newCap = max(needLen, cap(r.entries)*2, 8)
	case needLen > cap(r.entries):
		newCap = max(cap(r.entries)*2, 8)
	default:
		newCap = cap(r.entries)
	}
	newMapLen := int64(len(r.byFunc)) + 1
	newBytes := int64(newCap)*nativePtrBytes + newMapLen*goMapEntryMetaBytes
	return nativeRegPlan{
		newCap:   newCap,
		newBytes: newBytes,
		delta:    newBytes - oldBytes,
	}
}

func (r *nativeRegistry) commitRegister(nf *NativeFunc, plan nativeRegPlan) uint32 {
	if r.shared {
		entries := make([]*NativeFunc, len(r.entries), plan.newCap)
		copy(entries, r.entries)
		r.entries = entries
		byFunc := make(map[*NativeFunc]uint32, plan.newCap)
		maps.Copy(byFunc, r.byFunc)
		r.byFunc = byFunc
		r.shared = false
	} else if len(r.entries) == 0 {
		r.entries = make([]*NativeFunc, 1, plan.newCap)
		r.byFunc = make(map[*NativeFunc]uint32, plan.newCap)
	} else if len(r.entries)+1 > cap(r.entries) {
		entries := make([]*NativeFunc, len(r.entries), plan.newCap)
		copy(entries, r.entries)
		r.entries = entries
	}
	idx := uint32(len(r.entries))
	r.entries = append(r.entries, nf)
	r.byFunc[nf] = idx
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
	if nf == &bufBoxCloseDesc && r.bufBoxCloseIdx == 0 && idx <= 0xffff {
		r.bufBoxCloseIdx = uint16(idx)
	}
	r.ownedBytes = uint32(plan.newBytes)
	return idx
}

func (r *nativeRegistry) freeze() nativeRegistry {
	frozen := *r
	frozen.entries = slices.Clip(frozen.entries)
	frozen.ownedBytes = 0
	frozen.shared = len(frozen.entries) > 0
	*r = nativeRegistry{}
	return frozen
}

type nativeRegistryCheckpoint struct {
	saved nativeRegistry
}

func (r *nativeRegistry) checkpoint() nativeRegistryCheckpoint {
	return nativeRegistryCheckpoint{saved: *r}
}

// rollback reverts unpublished registrations added since cp and returns the metadata byte delta.
func (r *nativeRegistry) rollback(cp nativeRegistryCheckpoint) int64 {
	oldBytes := r.metaBytes()
	if cp.saved.shared || len(cp.saved.entries) == 0 {
		*r = cp.saved
		return r.metaBytes() - oldBytes
	}
	savedLen := len(cp.saved.entries)
	if len(r.entries) == savedLen {
		return 0
	}
	for k, idx := range r.byFunc {
		if int(idx) >= savedLen {
			delete(r.byFunc, k)
		}
	}
	if cap(r.entries) > cap(cp.saved.entries) {
		clear(cp.saved.entries[savedLen:cap(cp.saved.entries)])
		r.entries = cp.saved.entries
	} else {
		clear(r.entries[savedLen:])
		r.entries = r.entries[:savedLen]
	}
	r.sqrtIdx = cp.saved.sqrtIdx
	r.absIdx = cp.saved.absIdx
	r.bufBoxCloseIdx = cp.saved.bufBoxCloseIdx
	r.ownedBytes = cp.saved.ownedBytes
	return int64(r.ownedBytes) - oldBytes
}
