// Package profiling holds the VM-owned samples consumed by contrib/pprof.
// It has no dependency on pprof's wire format or HTTP.
package profiling

import (
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type Frame struct {
	Function  string
	File      string
	Line      int64
	StartLine int64
}

type Sample struct {
	Stack  []Frame // leaf first
	Values []int64
}

type Snapshot struct {
	Samples  []Sample
	Start    time.Time
	Duration time.Duration
	Period   int64
}

func StackKey(stack []Frame) string {
	var key strings.Builder
	for _, f := range stack {
		key.WriteString(strconv.Itoa(len(f.File)))
		key.WriteByte(':')
		key.WriteString(f.File)
		key.WriteString(strconv.Itoa(len(f.Function)))
		key.WriteByte(':')
		key.WriteString(f.Function)
		key.WriteByte(':')
		key.WriteString(strconv.FormatInt(f.StartLine, 10))
		key.WriteByte(':')
		key.WriteString(strconv.FormatInt(f.Line, 10))
		key.WriteByte(';')
	}
	return key.String()
}

// CPUPeriod bounds how often the VM refreshes the Lua stack attached to native
// Go CPU samples. These are safepoint snapshots, not asynchronous Lua unwinds.
const CPUPeriod = time.Millisecond

var CurrentCPU atomic.Pointer[CPU]

// CPUSampler is provided by contrib/pprof. All methods run on the VM's owning
// goroutine; the core neither reads runtime-private state nor starts a sampler.
type CPUSampler interface{ Enter([]Frame) CPUSpan }
type CPUSpan interface {
	Sample([]Frame)
	End()
}
type CPU struct{ sampler CPUSampler }

func StartCPU(sampler CPUSampler) (*CPU, error) {
	p := &CPU{sampler: sampler}
	if !CurrentCPU.CompareAndSwap(nil, p) {
		return nil, errors.New("Lua CPU profiling is already active")
	}
	return p, nil
}
func (p *CPU) Enter(stack []Frame) CPUSpan { return p.sampler.Enter(stack) }
func (p *CPU) Stop()                       { CurrentCPU.CompareAndSwap(p, nil) }
