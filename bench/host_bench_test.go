package bench_test

import (
	"testing"

	"github.com/yuchanns/moelua"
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

// --- Low-level vm embedding benchmarks (baseline parity) ---

func BenchmarkNewState(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		s := vm.NewState()
		_ = s
	}
}

func BenchmarkGoCallLua(b *testing.B) {
	proto := compileChunk(b, `return function(a, b) return a * 3 + b end`)
	s := vm.NewState()
	defer s.Close()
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
		if iv, ok := out[0].Int(); err != nil || !ok || iv != int64(i)*3+7 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkGoCallLua1(b *testing.B) {
	proto := compileChunk(b, `return function(a, b) return a * 3 + b end`)
	s := vm.NewState()
	defer s.Close()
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
		if iv, ok := out.Int(); err != nil || !ok || iv != int64(i)*3+7 {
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
	s := vm.NewState()
	defer s.Close()
	s.SetGlobal("host_add", s.NativeValue(&vm.NativeFunc{
		Name: "host_add",
		Fn: func(_ *vm.State, args []vm.Value) ([]vm.Value, error) {
			a, _ := args[0].Int()
			c, _ := args[1].Int()
			return []vm.Value{vm.IntValue(a + c)}, nil
		},
	}))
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
		if iv, ok := out[0].Int(); err != nil || !ok || iv != 500000500000 {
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
	s := vm.NewState()
	defer s.Close()
	s.SetGlobal("host_add", s.NativeValue(&vm.NativeFunc{
		Name: "host_add",
		FastFn: func(_ *vm.State, args []vm.Value) (vm.Value, error) {
			a, _ := args[0].Int()
			c, _ := args[1].Int()
			return vm.IntValue(a + c), nil
		},
	}))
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
		if iv, ok := out[0].Int(); err != nil || !ok || iv != 500000500000 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

// --- Public root package moelua benchmarks (single-core & multi-core) ---

func BenchmarkPublicNew(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		s := moelua.New()
		_ = s
	}
}

func BenchmarkPublicTemplateNewStateParallel(b *testing.B) {
	tmpl, err := moelua.NewTemplate(nil, moelua.WithLibs(moelua.LibSafe))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s := tmpl.NewState()
			_ = s.Close()
		}
	})
}

func BenchmarkPublicTemplateLibAllNewStateParallel(b *testing.B) {
	tmpl, err := moelua.NewTemplate(nil)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s := tmpl.NewState()
			_ = s.Close()
		}
	})
}

func BenchmarkPublicNewNoEnvParallel(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s := moelua.New(moelua.WithNoEnv())
			_ = s.Close()
		}
	})
}

func BenchmarkPublicGoCallLua1(b *testing.B) {
	ch, err := moelua.Compile("=bench", `return function(a, b) return a * 3 + b end`)
	if err != nil {
		b.Fatal(err)
	}
	s := moelua.New()
	defer s.Close()
	cl, err := s.Load(ch)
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
		if iv, ok := out.Int(); err != nil || !ok || iv != int64(i)*3+7 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkPublicGoCallLua1Parallel(b *testing.B) {
	ch, err := moelua.Compile("=bench", `return function(a, b) return a * 3 + b end`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		s := moelua.New(moelua.WithLibs(moelua.LibSafe))
		defer s.Close()
		cl, err := s.Load(ch)
		if err != nil {
			b.Fatal(err)
		}
		fn, err := s.Call1(cl)
		if err != nil {
			b.Fatal(err)
		}
		var i int64
		for pb.Next() {
			out, err := s.Call1(fn, moelua.Int(i), moelua.Int(7))
			if iv, ok := out.Int(); err != nil || !ok || iv != i*3+7 {
				b.Fatalf("unexpected: %v %v", out, err)
			}
			i++
		}
	})
}

func BenchmarkPublicLuaCallGoHostFast1M(b *testing.B) {
	ch, err := moelua.Compile("=bench", `
local host_add = host_add
return function(n)
  local acc = 0
  for i = 1, n do
    acc = host_add(acc, i)
  end
  return acc
end
`)
	if err != nil {
		b.Fatal(err)
	}
	s := moelua.New()
	defer s.Close()
	if err := s.RegisterFunc1("host_add", func(_ *moelua.State, args []moelua.Value) (moelua.Value, error) {
		a, _ := args[0].Int()
		c, _ := args[1].Int()
		return moelua.Int(a + c), nil
	}); err != nil {
		b.Fatal(err)
	}
	cl, err := s.Load(ch)
	if err != nil {
		b.Fatal(err)
	}
	fn, err := s.Call1(cl)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := s.Call1(fn, moelua.Int(1000000))
		if iv, ok := out.Int(); err != nil || !ok || iv != 500000500000 {
			b.Fatalf("unexpected: %v %v", out, err)
		}
	}
}

func BenchmarkPublicZeroAllocOps(b *testing.B) {
	s := moelua.New()
	defer s.Close()
	mt, _, err := s.NewMetatable("bench.bytes")
	if err != nil {
		b.Fatal(err)
	}
	ud, raw, err := s.NewUserdataBytes(32)
	if err != nil {
		b.Fatal(err)
	}
	raw[0] = 42
	if err := s.SetMetatable(ud, mt); err != nil {
		b.Fatal(err)
	}
	// Warm pin backing slice once.
	warm := s.Pin(ud)
	warm.Release()
	args := []moelua.Value{ud}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		g := s.Globals()
		_ = g.GetString("math")
		h := s.Pin(ud)
		buf, err := s.CheckUserdata[[]byte](args, 1, "bench.bytes")
		if err != nil || buf[0] != 42 {
			b.Fatalf("unexpected userdata: %v %v", buf, err)
		}
		h.Release()
	}
}
