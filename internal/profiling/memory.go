package profiling

import (
	"errors"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// StackSource is implemented by the VM. Only the owner goroutine calls it, and
// only for an allocation selected for sampling.
type StackSource interface{ ProfileStack() []Frame }

var CurrentMemory atomic.Pointer[MemorySession]

type MemorySession struct {
	Rate    int64
	start   time.Time
	mu      sync.Mutex
	stopped bool
	buckets map[string]*memoryBucket
}

type memoryBucket struct {
	stack  []Frame
	values [4]float64 // alloc_objects, alloc_space, inuse_objects, inuse_space
}

type allocation struct {
	bucket *memoryBucket
	bytes  int64
	weight float64
}

// Memory belongs to one Arena; a session never retains its Arena or State.
type Memory struct {
	Source  StackSource
	session *MemorySession
	budget  int64
	live    map[uint32]allocation
}

func StartMemory(rate int64) (*MemorySession, error) {
	if rate < 1 {
		rate = 512 * 1024
	}
	p := &MemorySession{Rate: rate, start: time.Now(), buckets: make(map[string]*memoryBucket)}
	if !CurrentMemory.CompareAndSwap(nil, p) {
		return nil, errors.New("Lua memory profiling is already active")
	}
	return p, nil
}

func (m *Memory) Alloc(ref uint32, size int64, stack []Frame) {
	p := CurrentMemory.Load()
	if p == nil {
		return
	}
	if m.session != p {
		m.session = p
		m.budget = nextSample(p.Rate)
		m.live = nil
	}
	m.budget -= size
	if m.budget > 0 {
		return
	}
	m.budget = nextSample(p.Rate)
	if stack == nil && m.Source != nil {
		stack = m.Source.ProfileStack()
	}
	if len(stack) == 0 {
		stack = []Frame{{Function: "[Lua VM allocation]"}}
	}
	weight := 1.0
	if p.Rate > 1 {
		weight = 1 / -math.Expm1(-float64(size)/float64(p.Rate))
	}
	key := StackKey(stack)
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	b := p.buckets[key]
	if b == nil {
		b = &memoryBucket{stack: stack}
		p.buckets[key] = b
	}
	b.values[0] += weight
	b.values[1] += float64(size) * weight
	b.values[2] += weight
	b.values[3] += float64(size) * weight
	p.mu.Unlock()
	if m.live == nil {
		m.live = make(map[uint32]allocation)
	}
	m.live[ref] = allocation{b, size, weight}
}

func nextSample(rate int64) int64 {
	if rate == 1 {
		return 1
	}
	return int64(rand.ExpFloat64()*float64(rate)) + 1
}

func (m *Memory) Active() bool { return m.session != nil }

func (m *Memory) Free(ref uint32) {
	p := m.session
	if CurrentMemory.Load() != p {
		m.session = nil
		m.live = nil
		return
	}
	a, ok := m.live[ref]
	if !ok {
		return
	}
	delete(m.live, ref)
	p.mu.Lock()
	if !p.stopped {
		a.bucket.values[2] -= a.weight
		a.bucket.values[3] -= float64(a.bytes) * a.weight
	}
	p.mu.Unlock()
}

func (m *Memory) Close() {
	p := m.session
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.stopped {
		for _, a := range m.live {
			a.bucket.values[2] -= a.weight
			a.bucket.values[3] -= float64(a.bytes) * a.weight
		}
	}
	p.mu.Unlock()
	m.session = nil
	m.live = nil
}

// Stop copies aggregate counters, without walking live VMs or Arenas.
func (p *MemorySession) Stop() Snapshot {
	CurrentMemory.CompareAndSwap(p, nil)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	out := Snapshot{Start: p.start, Duration: time.Since(p.start), Period: p.Rate}
	for _, b := range p.buckets {
		values := make([]int64, 4)
		for i, v := range b.values {
			values[i] = int64(math.Round(math.Max(0, v)))
		}
		out.Samples = append(out.Samples, Sample{Stack: b.stack, Values: values})
	}
	return out
}
