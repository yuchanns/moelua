package vm

import (
	"maps"
	"slices"
	"unsafe"
)

const (
	nativeFuncStructBytes = int64(unsafe.Sizeof(NativeFunc{}))
	nativePtrBytes        = int64(unsafe.Sizeof((*NativeFunc)(nil)))
	goMapEntryMetaBytes   = 32 // per-entry Go map bucket accounting unit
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
	newCap      int
	newBytes    int64
	delta       int64
	existingIdx uint32
	exists      bool
}

func (r *nativeRegistry) planRegister(nf *NativeFunc) nativeRegPlan {
	if idx, ok := r.byFunc[nf]; ok {
		return nativeRegPlan{existingIdx: idx, exists: true}
	}
	oldBytes := r.metaBytes()
	var oldDescBytes int64
	if !r.shared && r.ownedBytes > 0 {
		oldDescBytes = max(oldBytes-int64(cap(r.entries))*nativePtrBytes-int64(len(r.byFunc))*goMapEntryMetaBytes, 0)
	}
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
	newMapLen := int64(len(r.byFunc)) + 2
	newDescBytes := oldDescBytes + nativeFuncStructBytes
	newBytes := int64(newCap)*nativePtrBytes + newMapLen*goMapEntryMetaBytes + newDescBytes
	return nativeRegPlan{
		newCap:   newCap,
		newBytes: newBytes,
		delta:    newBytes - oldBytes,
	}
}

func (r *nativeRegistry) commitRegister(nf *NativeFunc, plan nativeRegPlan) uint32 {
	if plan.exists {
		return plan.existingIdx
	}
	if r.shared {
		entries := make([]*NativeFunc, len(r.entries), plan.newCap)
		copy(entries, r.entries)
		r.entries = entries
		r.byFunc = maps.Clone(r.byFunc)
		r.shared = false
	} else if len(r.entries) == 0 {
		r.entries = make([]*NativeFunc, 1, plan.newCap)
		r.byFunc = make(map[*NativeFunc]uint32)
	} else if len(r.entries)+1 > cap(r.entries) {
		entries := make([]*NativeFunc, len(r.entries), plan.newCap)
		copy(entries, r.entries)
		r.entries = entries
	}
	descriptor := *nf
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
