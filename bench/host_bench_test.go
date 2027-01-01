package bench_test

import (
	"testing"

	"github.com/yuchanns/moelua"
)

func compileChunk(b *testing.B, src string) *moelua.Chunk {
	b.Helper()
	c, err := moelua.Compile("=bench", src)
	if err != nil {
		b.Fatalf("compile failed: %v", err)
	}
	return c
}

func newBenchState(b *testing.B) *moelua.State {
	b.Helper()
	s, err := moelua.New()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(s.Close)
	return s
}

// Class (d): Go-host embedding microbenchmarks
func BenchmarkNewState(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		s, err := moelua.New()
		if err != nil {
			b.Fatal(err)
		}
		_ = s
	}
}

func BenchmarkGoCallLua(b *testing.B) {
	chunk := compileChunk(b, `return function(a, b) return a * 3 + b end`)
	s := newBenchState(b)
	cl, err := s.Load(chunk)
	if err != nil {
		b.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		out, err := s.Call(fn, moelua.Int(int64(i)), moelua.Int(7))
		if err != nil || out[0].Int() != int64(i)*3+7 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkGoCallLua1(b *testing.B) {
	chunk := compileChunk(b, `return function(a, b) return a * 3 + b end`)
	s := newBenchState(b)
	cl, err := s.Load(chunk)
	if err != nil {
		b.Fatal(err)
	}
	fn, err := s.Call1(cl)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		out, err := s.Call1(fn, moelua.Int(int64(i)), moelua.Int(7))
		if err != nil || out.Int() != int64(i)*3+7 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkLuaCallGoHost1M(b *testing.B) {
	chunk := compileChunk(b, `
local host_add = host_add
return function(n)
  local acc = 0
  for i = 1, n do
    acc = host_add(acc, i)
  end
  return acc
end
`)
	s := newBenchState(b)
	if err := s.RegisterFunc("host_add", func(_ *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return []moelua.Value{moelua.Int(args[0].Int() + args[1].Int())}, nil
	}); err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(chunk)
	if err != nil {
		b.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := s.Call(fn, moelua.Int(1000000))
		if err != nil || out[0].Int() != 500000500000 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkLuaCallGoHostFast1M(b *testing.B) {
	chunk := compileChunk(b, `
local host_add = host_add
return function(n)
  local acc = 0
  for i = 1, n do
    acc = host_add(acc, i)
  end
  return acc
end
`)
	s := newBenchState(b)
	if err := s.RegisterFunc1("host_add", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
		return moelua.Int(args[0].Int() + args[1].Int()), nil
	}); err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(chunk)
	if err != nil {
		b.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := s.Call(fn, moelua.Int(1000000))
		if err != nil || out[0].Int() != 500000500000 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}
