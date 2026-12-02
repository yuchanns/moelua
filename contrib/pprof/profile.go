// Package pprof serves Go and Lua profiles through one HTTP handler.
// Creating the handler does not start sampling.
package pprof

import (
	"io"
	"sort"
	"sync"

	wire "github.com/google/pprof/profile"
	"github.com/yuchanns/moelua/internal/profiling"
)

var cpu struct {
	sync.Mutex
	session *nativeCPU
	writer  io.Writer
}

// StartCPUProfile samples the whole Go process and adds Lua stack snapshots for
// executing MoeLua States. Their owner goroutines
// publish Lua stack snapshots at VM safepoints. Go runtime/pprof supplies the
// real CPU samples; goroutines are not pinned to operating system threads.
func StartCPUProfile(w io.Writer) error {
	cpu.Lock()
	defer cpu.Unlock()
	p, err := startNativeCPU()
	if err != nil {
		return err
	}
	cpu.session = p
	cpu.writer = w
	return nil
}

// StopCPUProfile writes the complete Go CPU profile with added Lua snapshots.
func StopCPUProfile() error {
	cpu.Lock()
	defer cpu.Unlock()
	if cpu.session == nil {
		return nil
	}
	data, err := cpu.session.stop()
	cpu.session = nil
	w := cpu.writer
	cpu.writer = nil
	if err != nil {
		return err
	}
	return data.Write(w)
}

type MemoryProfile struct{ session *profiling.MemorySession }

// StartMemoryProfile starts a process-wide allocation sampling window. rate is
// average bytes between samples; zero uses 512 KiB, one records every allocation.
func StartMemoryProfile(rate int64) (*MemoryProfile, error) {
	p, err := profiling.StartMemory(rate)
	if err != nil {
		return nil, err
	}
	return &MemoryProfile{p}, nil
}

// Stop writes allocations during the window and the subset still live at its end.
// Bytes are rounded Arena slot sizes, separate from Go heap backing allocations.
func (p *MemoryProfile) Stop(w io.Writer) error {
	return memoryProfile(p.session.Stop(), "inuse_space").Write(w)
}

func memoryProfile(s profiling.Snapshot, sampleType string) *wire.Profile {
	p := encode(s)
	p.SampleType = []*wire.ValueType{{Type: "alloc_objects", Unit: "count"}, {Type: "alloc_space", Unit: "bytes"}, {Type: "inuse_objects", Unit: "count"}, {Type: "inuse_space", Unit: "bytes"}}
	p.PeriodType = &wire.ValueType{Type: "space", Unit: "bytes"}
	p.DefaultSampleType = sampleType
	p.Comments = []string{"MoeLua Arena allocations during this sampling window; inuse is the subset still live at the end. Bytes include size-class rounding. Go heap backing storage overlaps this view."}
	return p
}

func encode(s profiling.Snapshot) *wire.Profile {
	p := &wire.Profile{TimeNanos: s.Start.UnixNano(), DurationNanos: int64(s.Duration), Period: s.Period}
	type funcKey struct {
		name, file string
		line       int64
	}
	funcs := make(map[funcKey]*wire.Function)
	locs := make(map[profiling.Frame]*wire.Location)
	sort.Slice(s.Samples, func(i, j int) bool {
		return profiling.StackKey(s.Samples[i].Stack) < profiling.StackKey(s.Samples[j].Stack)
	})
	for _, sample := range s.Samples {
		dst := &wire.Sample{Value: sample.Values}
		for _, f := range sample.Stack {
			loc := locs[f]
			if loc == nil {
				key := funcKey{f.Function, f.File, f.StartLine}
				fn := funcs[key]
				if fn == nil {
					fn = &wire.Function{ID: uint64(len(funcs) + 1), Name: f.Function, SystemName: f.Function, Filename: f.File, StartLine: f.StartLine}
					funcs[key] = fn
					p.Function = append(p.Function, fn)
				}
				loc = &wire.Location{ID: uint64(len(locs) + 1), Line: []wire.Line{{Function: fn, Line: f.Line}}}
				locs[f] = loc
				p.Location = append(p.Location, loc)
			}
			dst.Location = append(dst.Location, loc)
		}
		p.Sample = append(p.Sample, dst)
	}
	return p
}
