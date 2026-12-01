package pprof

import (
	"bytes"
	"context"
	"net/http/httptest"
	"reflect"
	gopprof "runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	wire "github.com/google/pprof/profile"
	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/internal/profiling"
)

func parse(t *testing.T, b *bytes.Buffer) *wire.Profile {
	t.Helper()
	p, err := wire.ParseData(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.CheckValid(); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestCPUIncludesLuaStack(t *testing.T) {
	for _, jit := range []bool{false, true} {
		name := "interpreter"
		if jit {
			name = "jit"
		}
		t.Run(name, func(t *testing.T) {
			var opts []moelua.Option
			if jit {
				opts = append(opts, moelua.WithJIT())
			}
			s := moelua.New(opts...)
			defer s.Close()
			if jit && !s.JITEnabled() {
				t.Skip("JIT unavailable in this build")
			}
			fn, err := s.LoadReader("@hotspots.lua", strings.NewReader(`
local function cold()
 local n=0; for i=1,100 do n=n+i end; return n
end
local function hot()
 local n=0; for i=1,1000000 do n=n+(i%17) end; return n
end
local function outer()
 local n=hot()
 n=n+cold(); return n
end
local n=outer();return n
`))
			if err != nil {
				t.Fatal(err)
			}
			capture, err := startNativeCPU()
			if err != nil {
				t.Fatal(err)
			}
			var runErr error
			until := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(until) {
				if _, runErr = s.Call(fn); runErr != nil {
					break
				}
			}
			p, stopErr := capture.stop()
			if runErr != nil {
				t.Fatal(runErr)
			}
			if stopErr != nil {
				t.Fatal(stopErr)
			}
			if err := p.CheckValid(); err != nil {
				t.Fatal(err)
			}
			raw := parse(t, &capture.raw)
			if len(p.Sample) != len(raw.Sample) {
				t.Fatal("native CPU samples were removed")
			}
			var maxNativeID uint64
			for _, loc := range raw.Location {
				if loc.ID > maxNativeID {
					maxNativeID = loc.ID
				}
			}
			for i, sample := range p.Sample {
				if !reflect.DeepEqual(sample.Value, raw.Sample[i].Value) {
					t.Fatal("native CPU weights changed")
				}
				var before, after []uint64
				for _, loc := range raw.Sample[i].Location {
					before = append(before, loc.ID)
				}
				for _, loc := range sample.Location {
					if loc.ID <= maxNativeID {
						after = append(after, loc.ID)
					}
				}
				if !reflect.DeepEqual(before, after) {
					t.Fatal("native Go stack was changed")
				}
			}
			var cpuNS int64
			hot := false
			deep := false
			for _, sample := range p.Sample {
				cpuNS += sample.Value[1]
				if len(sample.Location) >= 3 {
					deep = true
				}
				for _, l := range sample.Location {
					for _, line := range l.Line {
						if line.Function.Name == "hot" && line.Function.Filename == "hotspots.lua" {
							hot = true
						}
					}
				}
			}
			if cpuNS <= 0 || !hot || !deep {
				t.Fatalf("cpu=%d hot=%v nested stack=%v\nraw profile:\n%s\nenriched profile:\n%s", cpuNS, hot, deep, raw, p)
			}
			t.Logf("%s: %d distinct stacks, %.2f ms native CPU", name, len(p.Sample), float64(cpuNS)/1e6)
		})
	}
}
func TestMemoryAllocationAndClose(t *testing.T) {
	s := moelua.New()
	fn, err := s.LoadReader("@allocations.lua", strings.NewReader(`
local function allocate_hot()
 local t={};for i=1,1000 do t[i]=string.rep("x",1024)..i end;return t
end
keep=allocate_hot()
`))
	if err != nil {
		t.Fatal(err)
	}
	p, err := StartMemoryProfile(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(fn); err != nil {
		t.Fatal(err)
	}
	s.Close()
	var b bytes.Buffer
	if err := p.Stop(&b); err != nil {
		t.Fatal(err)
	}
	prof := parse(t, &b)
	var alloc, inuse, hot int64
	for _, sample := range prof.Sample {
		alloc += sample.Value[1]
		inuse += sample.Value[3]
		for _, l := range sample.Location {
			for _, line := range l.Line {
				if line.Function.Name == "allocate_hot" {
					hot += sample.Value[1]
				}
			}
		}
	}
	if alloc < 1024*1000 || hot < 1024*1000 || inuse != 0 {
		t.Fatalf("alloc=%d hot=%d inuse after Close=%d", alloc, hot, inuse)
	}
}
func TestHandlerIdleAndCapture(t *testing.T) {
	h := Handler()
	if profiling.CurrentCPU.Load() != nil || profiling.CurrentMemory.Load() != nil {
		t.Fatal("handler started sampling")
	}
	r := httptest.NewRequest("GET", "/debug/pprof/lua/allocs?seconds=0.001", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body)
	}
	p := parse(t, w.Body)
	if p.DefaultSampleType != "alloc_space" {
		t.Fatal(p.DefaultSampleType)
	}
	if profiling.CurrentMemory.Load() != nil {
		t.Fatal("request left sampling active")
	}
}

func TestCPUDynamicStartConcurrentStates(t *testing.T) {
	ready := make(chan struct{}, 2)
	proceed := make(chan struct{})
	errors := make(chan error, 2)
	var until time.Time
	var wg sync.WaitGroup
	for _, file := range []string{"worker_a.lua", "worker_b.lua"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := moelua.New()
			defer s.Close()
			s.RegisterFunc("ready", func(*moelua.State, []moelua.Value) ([]moelua.Value, error) {
				ready <- struct{}{}
				<-proceed
				return nil, nil
			})
			s.RegisterFunc("running", func(*moelua.State, []moelua.Value) ([]moelua.Value, error) {
				return []moelua.Value{moelua.Bool(time.Now().Before(until))}, nil
			})
			fn, err := s.LoadReader("@"+file, strings.NewReader(`ready(); local n=0;repeat for i=1,1000000 do n=n+i%19 end until not running();return n`))
			if err == nil {
				_, err = s.Call(fn)
			}
			errors <- err
		}()
	}
	<-ready
	<-ready
	var buf bytes.Buffer
	if err := StartCPUProfile(&buf); err != nil {
		t.Fatal(err)
	}
	until = time.Now().Add(500 * time.Millisecond)
	close(proceed)
	wg.Wait()
	if err := StopCPUProfile(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for _, f := range parse(t, &buf).Function {
		seen[f.Filename] = true
	}
	if !seen["worker_a.lua"] || !seen["worker_b.lua"] {
		t.Fatal(seen)
	}
}

func TestCPUExcludesSleepingHostAndPreservesHooks(t *testing.T) {
	s := moelua.New()
	defer s.Close()
	s.RegisterFunc("sleep", func(*moelua.State, []moelua.Value) ([]moelua.Value, error) {
		time.Sleep(150 * time.Millisecond)
		return nil, nil
	})
	fn, err := s.LoadReader("@sleep.lua", strings.NewReader(`
 local calls=0
 debug.sethook(function() calls=calls+1 end,"",100)
 local busy=0;for i=1,2000 do busy=busy+i end
 local co=coroutine.create(function()
  local x=0;for i=1,20000 do x=x+i end
  sleep(); return x
 end)
 assert(coroutine.resume(co))
 debug.sethook()
 assert(calls>0)
 `))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = StartCPUProfile(&buf); err != nil {
		t.Fatal(err)
	}
	_, runErr := s.Call(fn)
	if err = StopCPUProfile(); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	var total int64
	for _, sample := range parse(t, &buf).Sample {
		total += sample.Value[1]
	}
	if total < 0 || total >= int64(130*time.Millisecond) {
		t.Fatalf("CPU including sleeping host = %s", time.Duration(total))
	}
}

func TestCaptureCancellationAndRetainedMemory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, httptest.NewRequest("GET", "/debug/pprof/lua/heap?seconds=30", nil).WithContext(ctx))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	parse(t, w.Body)
	if profiling.CurrentMemory.Load() != nil {
		t.Fatal("canceled capture still active")
	}
	s := moelua.New()
	defer s.Close()
	fn, err := s.LoadReader("@retain.lua", strings.NewReader(`keep={};for i=1,100 do keep[i]=string.rep("retained",1024)..i end`))
	if err != nil {
		t.Fatal(err)
	}
	mem, err := StartMemoryProfile(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Call(fn); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = mem.Stop(&buf); err != nil {
		t.Fatal(err)
	}
	var allocated, live int64
	for _, sample := range parse(t, &buf).Sample {
		allocated += sample.Value[1]
		live += sample.Value[3]
	}
	if live < 819200 || live > allocated {
		t.Fatalf("allocated=%d retained=%d", allocated, live)
	}
}

func TestNativeCollectorPreservesCallerLabels(t *testing.T) {
	s := moelua.New()
	defer s.Close()
	fn, err := s.LoadReader("@labels.lua", strings.NewReader(`local n=0;for i=1,1000000 do n=n+i%23 end;return n`))
	if err != nil {
		t.Fatal(err)
	}
	gopprof.Do(context.Background(), gopprof.Labels("tenant", "example"), func(context.Context) {
		before := getProfLabel()
		var b bytes.Buffer
		if err := StartCPUProfile(&b); err != nil {
			t.Fatal(err)
		}
		var runErr error
		until := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(until) {
			if _, runErr = s.Call(fn); runErr != nil {
				break
			}
		}
		if err := StopCPUProfile(); err != nil {
			t.Fatal(err)
		}
		if runErr != nil {
			t.Fatal(runErr)
		}
		if getProfLabel() != before {
			t.Fatal("caller labels were not restored")
		}
		p := parse(t, &b)
		if len(p.Sample) == 0 {
			t.Fatal("no native CPU samples")
		}
		seenLua := false
		for _, sample := range p.Sample {
			lua := false
			for _, loc := range sample.Location {
				for _, line := range loc.Line {
					if line.Function.Filename == "labels.lua" {
						lua = true
					}
				}
			}
			if !lua {
				continue
			}
			seenLua = true
			if v := sample.Label["tenant"]; len(v) != 1 || v[0] != "example" {
				t.Fatal(sample.Label)
			}
		}
		if !seenLua {
			t.Fatal("no Lua samples with caller labels")
		}
	})
}
