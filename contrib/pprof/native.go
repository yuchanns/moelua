package pprof

import (
	"bytes"
	"context"
	"fmt"
	gopprof "runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	wire "github.com/google/pprof/profile"
	"github.com/yuchanns/moelua/internal/profiling"
)

// Go 1.27's runtime/pprof.labelMap contains label.Set, whose only field is this
// sorted slice. The module requires Go 1.27. Preserve the caller's labels rather
// than replacing their profiling context with context.Background().
type runtimeLabel struct{ Key, Value string }
type runtimeLabels struct{ List []runtimeLabel }

// These runtime-supported linkname entry points are also used by localsession.
// Their scope is goroutine labels; CPU sampling still uses the public Go API.
//
//go:linkname getProfLabel runtime/pprof.runtime_getProfLabel
func getProfLabel() unsafe.Pointer

//go:linkname setProfLabel runtime/pprof.runtime_setProfLabel
func setProfLabel(unsafe.Pointer)

const stackLabel = "moelua.cpu.stack"

var captureSequence atomic.Uint64

type nativeCPU struct {
	raw    bytes.Buffer
	core   *profiling.CPU
	mu     sync.Mutex
	ids    map[string]string
	stacks map[string][]profiling.Frame
	prefix string
}
type nativeSpan struct {
	capture  *nativeCPU
	previous unsafe.Pointer
	base     context.Context
	labels   map[string]unsafe.Pointer
}

func startNativeCPU() (*nativeCPU, error) {
	p := &nativeCPU{ids: make(map[string]string), stacks: make(map[string][]profiling.Frame), prefix: strconv.FormatUint(captureSequence.Add(1), 10) + ":"}
	if err := gopprof.StartCPUProfile(&p.raw); err != nil {
		return nil, err
	}
	core, err := profiling.StartCPU(p)
	if err != nil {
		gopprof.StopCPUProfile()
		return nil, err
	}
	p.core = core
	return p, nil
}
func (p *nativeCPU) Enter(stack []profiling.Frame) profiling.CPUSpan {
	previous := getProfLabel()
	var pairs []string
	if previous != nil {
		for _, label := range (*runtimeLabels)(previous).List {
			if label.Key != stackLabel {
				pairs = append(pairs, label.Key, label.Value)
			}
		}
	}
	span := &nativeSpan{capture: p, previous: previous, base: gopprof.WithLabels(context.Background(), gopprof.Labels(pairs...)), labels: make(map[string]unsafe.Pointer)}
	span.Sample(stack)
	return span
}
func (s *nativeSpan) Sample(stack []profiling.Frame) {
	key := profiling.StackKey(stack)
	if label, ok := s.labels[key]; ok {
		setProfLabel(label)
		return
	}
	p := s.capture
	p.mu.Lock()
	id := p.ids[key]
	if id == "" {
		// A host call can outlive Stop; its old label must not match a new capture.
		id = p.prefix + strconv.Itoa(len(p.ids)+1)
		p.ids[key] = id
		p.stacks[id] = stack
	}
	p.mu.Unlock()
	gopprof.SetGoroutineLabels(gopprof.WithLabels(s.base, gopprof.Labels(stackLabel, id)))
	s.labels[key] = getProfLabel()
}
func (s *nativeSpan) End() { setProfLabel(s.previous) }

func (p *nativeCPU) stop() (*wire.Profile, error) {
	p.core.Stop()
	gopprof.StopCPUProfile()
	raw, err := wire.ParseData(p.raw.Bytes())
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := raw.Copy()
	out.DefaultSampleType = "cpu"
	out.Comments = append(out.Comments, "All Go CPU samples, weights, mappings and stack frames are preserved. Added Lua frames are the latest owner-published safepoint snapshot (refresh target 1ms), not an asynchronous Lua unwind. Inlined JIT work is attributed to its containing function.")
	var nextFunction, nextLocation uint64
	for _, f := range out.Function {
		if f.ID > nextFunction {
			nextFunction = f.ID
		}
	}
	for _, l := range out.Location {
		if l.ID > nextLocation {
			nextLocation = l.ID
		}
	}
	funcs := map[string]*wire.Function{}
	locs := map[profiling.Frame]*wire.Location{}
	for _, sample := range out.Sample {
		ids := sample.Label[stackLabel]
		delete(sample.Label, stackLabel)
		at := luaBoundary(sample)
		if len(ids) == 0 || at < 0 {
			continue
		}
		stack := p.stacks[ids[0]]
		if len(stack) == 0 {
			continue
		}
		lua := make([]*wire.Location, 0, len(stack))
		for _, f := range stack {
			loc := locs[f]
			if loc == nil {
				key := fmt.Sprintf("%s\x00%s\x00%d", f.Function, f.File, f.StartLine)
				fn := funcs[key]
				if fn == nil {
					nextFunction++
					fn = &wire.Function{ID: nextFunction, Name: f.Function, SystemName: f.Function, Filename: f.File, StartLine: f.StartLine}
					funcs[key] = fn
					out.Function = append(out.Function, fn)
				}
				nextLocation++
				loc = &wire.Location{ID: nextLocation, Line: []wire.Line{{Function: fn, Line: f.Line}}}
				locs[f] = loc
				out.Location = append(out.Location, loc)
			}
			lua = append(lua, loc)
		}
		locations := make([]*wire.Location, 0, len(sample.Location)+len(lua))
		locations = append(locations, sample.Location[:at]...)
		locations = append(locations, lua...)
		locations = append(locations, sample.Location[at:]...)
		sample.Location = locations
	}
	return out, nil
}

// Newly spawned host goroutines inherit Go labels. Their independent work must
// not be attributed to Lua merely because they inherited our snapshot ID.
func luaBoundary(s *wire.Sample) int {
	// sigprof keeps a raw PC instead of _ExternalCode when the unknown code is
	// below the Go executable's etext, as with Windows JIT allocations. Its
	// fallback stack is exactly [unknown PC, runtime._System]. Keep both native
	// locations and insert the snapshot at the same boundary as _ExternalCode.
	if len(s.Location) == 2 && unmappedNativePC(s.Location[0]) {
		for _, line := range s.Location[1].Line {
			if line.Function != nil && line.Function.Name == "runtime._System" {
				return 0
			}
		}
	}
	for i, loc := range s.Location {
		for _, line := range loc.Line {
			if line.Function == nil {
				continue
			}
			name := line.Function.Name
			if strings.HasPrefix(name, "github.com/yuchanns/moelua/vm.") || name == "runtime._ExternalCode" {
				return i
			}
		}
	}
	return -1
}

func unmappedNativePC(loc *wire.Location) bool {
	if loc.Address == 0 || loc.Mapping != nil {
		return false
	}
	for _, line := range loc.Line {
		if line.Function != nil && (line.Function.Name != "" || line.Function.Filename != "") {
			return false
		}
	}
	return true
}
