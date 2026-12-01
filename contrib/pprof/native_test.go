package pprof

import (
	"testing"

	wire "github.com/google/pprof/profile"
)

func TestLuaBoundaryNativeFallback(t *testing.T) {
	named := func(name string) *wire.Location {
		return &wire.Location{Line: []wire.Line{{Function: &wire.Function{Name: name}}}}
	}
	system := named("runtime._System")
	// Matches the Go 1.27 Windows profile: an unmapped PC with an empty function.
	unknown := &wire.Location{Address: 0x1abc7480580, Line: []wire.Line{{Function: &wire.Function{}}}}
	mappedUnknown := *unknown
	mappedUnknown.Mapping = &wire.Mapping{ID: 1}
	for _, tc := range []struct {
		name      string
		locations []*wire.Location
		want      int
	}{
		{"vm", []*wire.Location{named("host.work"), named("github.com/yuchanns/moelua/vm.(*State).runJIT")}, 1},
		{"external marker", []*wire.Location{named("runtime._ExternalCode"), system}, 0},
		{"windows raw PC", []*wire.Location{unknown, system}, 0},
		{"raw PC without line", []*wire.Location{{Address: unknown.Address}, system}, 0},
		{"unrelated Go", []*wire.Location{named("host.work"), named("runtime.goexit")}, -1},
		{"system only", []*wire.Location{system}, -1},
		{"raw PC only", []*wire.Location{unknown}, -1},
		{"GC fallback", []*wire.Location{unknown, named("runtime._GC")}, -1},
		{"known function", []*wire.Location{named("host.work"), system}, -1},
		{"mapped code", []*wire.Location{&mappedUnknown, system}, -1},
		{"zero PC", []*wire.Location{{}, system}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := luaBoundary(&wire.Sample{Location: tc.locations}); got != tc.want {
				t.Fatalf("boundary=%d, want %d", got, tc.want)
			}
		})
	}
}
