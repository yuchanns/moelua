package arena

import (
	"math/bits"
	"unsafe"
)

// SliceBytes counts the backing storage owned by a slice, including unused slots.
func SliceBytes[T any](s []T) int64 {
	return int64(cap(s)) * int64(unsafe.Sizeof(*new(T)))
}

// Grow metadata with a known capacity. Built-in append may round differently
// for each element type, so a byte limit cannot predict its resulting capacity.
func capacity(current, need int) int {
	for current < need {
		current = max(1, 2*current)
	}
	return current
}

func GrowthBytes[T any](s []T, extra int) int64 {
	return int64(capacity(cap(s), len(s)+extra)-cap(s)) * int64(unsafe.Sizeof(*new(T)))
}

func Append[T any](s []T, v T) []T {
	if len(s) == cap(s) {
		grown := make([]T, len(s), capacity(cap(s), len(s)+1))
		copy(grown, s)
		s = grown
	}
	return append(s, v)
}

// A new directory entry is needed only when no IDs remain. Provision its
// return slot at the same time so Free never has to grow an index.
func appendDirectory[T any](entries []T, v T, ids []uint32) ([]T, []uint32) {
	entries = Append(entries, v)
	if cap(entries) > cap(ids) {
		ids = make([]uint32, 0, cap(entries))
	}
	return entries, ids
}

func directoryGrowth[T any](entries []T, extra int) int64 {
	delta := capacity(cap(entries), len(entries)+extra) - cap(entries)
	return int64(delta) * int64(unsafe.Sizeof(*new(T))+unsafe.Sizeof(uint32(0)))
}

func (a *Arena) MetadataBytes() int64 {
	return SliceBytes(a.pages) + SliceBytes(a.pagePtrs) + SliceBytes(a.pageMeta) +
		SliceBytes(a.largeSpans) + SliceBytes(a.freePageIDs) + SliceBytes(a.freeLargeIDs) +
		a.bitmapBytes + a.sharedBitmapBytes
}

func (g *GoRefs) MetadataBytes() int64 { return SliceBytes(g.slots) }

func (g *GoRefs) GrowthBytes() int64 {
	if g.freeHead != 0 {
		return 0
	}
	return GrowthBytes(g.slots, 1)
}

func (c *Collector) MetadataBytes() int64 {
	return SliceBytes(c.gray) + SliceBytes(c.grayAgain) + SliceBytes(c.weak) +
		SliceBytes(c.allWeak) + SliceBytes(c.ephemeron) + SliceBytes(c.ephemeronClear)
}

// Batch describes the allocations that must fit together before the VM can
// publish an object. Reprice against the current arena after an emergency GC.
type Batch struct {
	bytes   int64
	large   int
	classes uint32
	slots   [NumClasses]int
}

func (b *Batch) Add(size int) {
	if size == 0 {
		return
	}
	cls, rounded := SizeClassFor(size)
	b.bytes += int64(rounded)
	if cls == LargeClass {
		b.large++
		return
	}
	b.classes |= 1 << cls
	b.slots[cls]++
}

func (b *Batch) Cost(a *Arena) int64 {
	n := b.bytes
	pages := 0
	for mask := b.classes; mask != 0; mask &= mask - 1 {
		cls := uint8(bits.TrailingZeros32(mask))
		need := b.slots[cls]
		pid := a.classAvail[cls]
		if need == 1 && pid != 0 {
			continue
		}
		for need > 0 && pid != 0 {
			p := &a.pageMeta[pid]
			need -= int(p.capWords/classWords[cls]) - int(p.liveCount)
			pid = p.nextAvail
		}
		for opened := a.classOpened[cls]; need > 0; opened = min(opened+1, maxClassOpened) {
			slots := nextPageBytes(cls, opened) / int(classSizes[cls])
			n += bitmapWords(slots) * 8
			need -= slots
			pages++
		}
	}
	if pages <= len(a.freePageIDs) && b.large <= len(a.freeLargeIDs) {
		return n
	}
	pages -= len(a.freePageIDs)
	return n + directoryGrowth(a.pages, pages) + GrowthBytes(a.pagePtrs, pages) +
		GrowthBytes(a.pageMeta, pages) + directoryGrowth(a.largeSpans, b.large-len(a.freeLargeIDs))
}

func bitmapWords(slots int) int64 { return int64((slots + 63) / 64) }

func (a *Arena) Cost(sizes ...int) int64 {
	if len(sizes) == 1 && sizes[0] > 0 {
		cls, rounded := SizeClassFor(sizes[0])
		if cls != LargeClass && a.classAvail[cls] != 0 {
			return int64(rounded)
		}
	}
	var b Batch
	for _, size := range sizes {
		b.Add(size)
	}
	return b.Cost(a)
}
