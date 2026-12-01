package pprof

import (
	"fmt"
	"net/http"
	gohttp "net/http/pprof"
	"strconv"
	"time"

	"github.com/yuchanns/moelua/internal/profiling"
)

// Handler serves ordinary Go profiles and Lua profiles on a private mux. Mount it
// on /debug/pprof/ of an application mux, or use it as the HTTP server's handler.
// Lua sampling starts only when a capture is requested.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/debug/pprof/" {
			gohttp.Index(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Go and Lua profiles</title><h1>Go and Lua profiles</h1><p>CPU and Lua allocation captures run for 30 seconds by default. Use ?seconds=5 to change the window.</p><ul><li><a href="profile?seconds=5">CPU (Go with Lua stack snapshots)</a></li><li><a href="heap">Go heap</a></li><li><a href="allocs">Go allocations</a></li><li><a href="lua/heap?seconds=5">Lua live allocations from this window</a></li><li><a href="lua/allocs?seconds=5">Lua allocations</a></li><li><a href="goroutine">Go goroutines</a></li><li><a href="block">Go blocking</a></li><li><a href="mutex">Go mutex</a></li><li><a href="trace?seconds=5">Go trace</a></li></ul>`)
	})
	mux.HandleFunc("/debug/pprof/cmdline", gohttp.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", captureCPU)
	mux.HandleFunc("/debug/pprof/symbol", gohttp.Symbol)
	mux.HandleFunc("/debug/pprof/trace", gohttp.Trace)
	mux.HandleFunc("/debug/pprof/lua/heap", captureMemory)
	mux.HandleFunc("/debug/pprof/lua/allocs", captureMemory)
	return mux
}

func captureDuration(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	seconds := 30.0
	if q := r.URL.Query().Get("seconds"); q != "" {
		n, err := strconv.ParseFloat(q, 64)
		if err != nil || !(n > 0) || n > float64(time.Duration(1<<63-1))/float64(time.Second) {
			http.Error(w, "seconds must be a positive duration", http.StatusBadRequest)
			return 0, false
		}
		seconds = n
	}
	return time.Duration(seconds * float64(time.Second)), true
}

func waitCapture(r *http.Request, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.Context().Done():
	}
}

func captureCPU(w http.ResponseWriter, r *http.Request) {
	d, ok := captureDuration(w, r)
	if !ok {
		return
	}
	p, err := startNativeCPU()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	waitCapture(r, d)
	result, err := p.stop()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="cpu.pprof"`)
	_ = result.Write(w)
}

func captureMemory(w http.ResponseWriter, r *http.Request) {
	d, ok := captureDuration(w, r)
	if !ok {
		return
	}
	p, err := profiling.StartMemory(0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	waitCapture(r, d)
	sampleType := "inuse_space"
	if r.URL.Path == "/debug/pprof/lua/allocs" {
		sampleType = "alloc_space"
	}
	result := memoryProfile(p.Stop(), sampleType)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="lua-memory.pprof"`)
	_ = result.Write(w)
}
