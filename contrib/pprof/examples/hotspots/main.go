// Run with go run ./examples/hotspots, then capture /debug/pprof/lua/profile or
// /debug/pprof/lua/allocs with go tool pprof. No State registration is required.
package main

import (
	"context"
	_ "embed"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"

	"github.com/yuchanns/moelua"
	luapprof "github.com/yuchanns/moelua/contrib/pprof"
)

//go:embed hotspots.lua
var workload string

func main() {
	address := flag.String("listen", "127.0.0.1:6060", "HTTP listen address")
	jit := flag.Bool("jit", false, "enable Lua JIT")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var options []moelua.Option
		if *jit {
			options = append(options, moelua.WithJIT())
		}
		s := moelua.New(options...)
		defer s.Close()
		fn, err := s.LoadReader("@hotspots.lua", strings.NewReader(workload))
		if err != nil {
			log.Fatal(err)
		}
		for ctx.Err() == nil {
			if _, err := s.Call(fn); err != nil {
				log.Fatal(err)
			}
		}
	}()
	server := &http.Server{Addr: *address, Handler: luapprof.Handler()}
	go func() {
		log.Printf("Lua hotspots: http://%s/debug/pprof/ (JIT=%v)", *address, *jit)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	_ = server.Close()
	<-done
}
