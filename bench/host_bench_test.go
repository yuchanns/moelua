package bench_test

import (
	"testing"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/vm"
)

func compileChunk(b *testing.B, src string) *bytecode.Proto {
	b.Helper()
	p, err := compiler.Compile("=bench", src)
	if err != nil {
		b.Fatalf("compile failed: %v", err)
	}
	return p
}

func newBenchState(b *testing.B) *vm.State {
	b.Helper()
	s, err := vm.NewStateWithLibs(vm.LibAll, false, 0, nil)
	if err != nil {
		b.Fatal(err)
	}
	return s
}

// Class (d): Go-host embedding microbenchmarks
func BenchmarkNewState(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		s, err := vm.NewStateWithLibs(vm.LibAll, false, 0, nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = s
	}
}

func BenchmarkGoCallLua(b *testing.B) {
	proto := compileChunk(b, `return function(a, b) return a * 3 + b end`)
	s := newBenchState(b)
	cl, err := s.Load(proto)
	if err != nil {
		b.Fatal(err)
	}
	res, err := s.Call(vm.ClosureValue(cl))
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		out, err := s.Call(fn, vm.IntValue(int64(i)), vm.IntValue(7))
		if err != nil || out[0].Int() != int64(i)*3+7 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkGoCallLua1(b *testing.B) {
	proto := compileChunk(b, `return function(a, b) return a * 3 + b end`)
	s := newBenchState(b)
	cl, err := s.Load(proto)
	if err != nil {
		b.Fatal(err)
	}
	fn, err := s.Call1(vm.ClosureValue(cl))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		out, err := s.Call1(fn, vm.IntValue(int64(i)), vm.IntValue(7))
		if err != nil || out.Int() != int64(i)*3+7 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkLuaCallGoHost1M(b *testing.B) {
	proto := compileChunk(b, `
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
	native1, err := s.NewNative(&vm.NativeFunc{
		Name: "host_add",
		Fn: func(_ *vm.State, args []vm.Value) ([]vm.Value, error) {
			return []vm.Value{vm.IntValue(args[0].Int() + args[1].Int())}, nil
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	if err := s.SetGlobalMM("host_add", native1); err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(proto)
	if err != nil {
		b.Fatal(err)
	}
	res, err := s.Call(vm.ClosureValue(cl))
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := s.Call(fn, vm.IntValue(1000000))
		if err != nil || out[0].Int() != 500000500000 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkLuaCallGoHostFast1M(b *testing.B) {
	proto := compileChunk(b, `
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
	native2, err := s.NewNative(&vm.NativeFunc{
		Name: "host_add",
		FastFn: func(_ *vm.State, args []vm.Value) (vm.Value, error) {
			return vm.IntValue(args[0].Int() + args[1].Int()), nil
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	if err := s.SetGlobalMM("host_add", native2); err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(proto)
	if err != nil {
		b.Fatal(err)
	}
	res, err := s.Call(vm.ClosureValue(cl))
	if err != nil {
		b.Fatal(err)
	}
	fn := res[0]
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := s.Call(fn, vm.IntValue(1000000))
		if err != nil || out[0].Int() != 500000500000 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}
