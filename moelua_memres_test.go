package moelua_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/vm"
)

type testMemResource struct {
	name                                  string
	capBytes, liveBytes                   int64
	failAfter, failSizeOnce, failSizeHits int
	allocs, reallocs, attempts, badFrees  int
	watchRetired                          bool
	live                                  map[*byte]int
	retired                               [][]byte
	onOp                                  func(op string)
	onFreeInspect                         func(buf []byte)
}

func newTestMemResource(name string, capBytes int64) *testMemResource {
	return &testMemResource{name: name, capBytes: capBytes, live: make(map[*byte]int)}
}

func (r *testMemResource) deny(size int, delta int64) bool {
	r.attempts++
	if r.failSizeOnce > 0 && size == r.failSizeOnce {
		r.failSizeHits++
		return r.failSizeHits == 1
	}
	return (r.failAfter > 0 && r.attempts >= r.failAfter) || (r.capBytes > 0 && r.liveBytes+delta > r.capBytes)
}

func (r *testMemResource) poison(buf []byte) {
	if r.onFreeInspect != nil {
		r.onFreeInspect(buf)
	}
	for i := range buf {
		buf[i] = 0xDD
	}
	if r.watchRetired && len(buf) >= 32768 {
		r.retired = append(r.retired, buf)
	}
}

func (r *testMemResource) Alloc(size int) ([]byte, error) {
	if r.onOp != nil {
		r.onOp("alloc")
	}
	if r.deny(size, int64(size)) {
		return nil, errors.New("denied")
	}
	buf := make([]byte, size)
	r.live[unsafe.SliceData(buf)] = size
	r.liveBytes += int64(size)
	r.allocs++
	return buf, nil
}

func (r *testMemResource) Realloc(buf []byte, newSize int) ([]byte, error) {
	if r.onOp != nil {
		r.onOp("realloc")
	}
	ptr := unsafe.SliceData(buf)
	oldLen, ok := r.live[ptr]
	if !ok || oldLen != len(buf) {
		r.badFrees++
		return nil, errors.New("unowned")
	}
	delta := int64(newSize) - int64(oldLen)
	if r.deny(newSize, delta) {
		return nil, errors.New("denied")
	}
	next := make([]byte, newSize)
	copy(next, buf[:min(len(buf), newSize)])
	r.poison(buf)
	delete(r.live, ptr)
	r.live[unsafe.SliceData(next)] = newSize
	r.liveBytes += delta
	r.reallocs++
	return next, nil
}

func (r *testMemResource) Free(buf []byte) {
	if r.onOp != nil {
		r.onOp("free")
	}
	ptr := unsafe.SliceData(buf)
	oldLen, ok := r.live[ptr]
	if !ok || oldLen != len(buf) {
		r.badFrees++
		return
	}
	r.poison(buf)
	delete(r.live, ptr)
	r.liveBytes -= int64(oldLen)
}

func (r *testMemResource) assertClean(t *testing.T) {
	t.Helper()
	if len(r.live) != 0 || r.liveBytes != 0 || r.badFrees != 0 {
		t.Fatalf("resource %q not clean: live=%d bytes=%d bad=%d", r.name, len(r.live), r.liveBytes, r.badFrees)
	}
}

type ifaceWrapRes struct {
	*testMemResource
	Meta any // dynamically holds an uncomparable slice
}

func TestMemoryResource(t *testing.T) {
	t.Run("template_clone_and_close", func(t *testing.T) {
		b1, b2 := newTestMemResource("b1", 0), newTestMemResource("b2", 0)
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			if _, err := s.DoString(`FROZEN_BIG = string.rep("Z", 64*1024); BOOT_T = {1,2,3}`); err != nil {
				return err
			}
			if prev, err := s.SetMemoryResource(b2); err != nil || prev != b1 {
				return fmt.Errorf("setup swap = (%v, %v)", prev, err)
			}
			_, err := s.DoString(`BOOT_T2 = { k = "ok" }`)
			return err
		}, moelua.WithLibs(moelua.LibSafe), moelua.WithMemoryResource(b1))
		mustOK(t, err)
		if b1.allocs == 0 || b2.allocs == 0 {
			t.Fatalf("setup allocs: b1=%d b2=%d", b1.allocs, b2.allocs)
		}
		b1.assertClean(t)
		b2.assertClean(t)

		failRes := newTestMemResource("failClone", 0)
		failRes.failAfter = 1
		if _, err := tmpl.NewState(moelua.WithMemoryResource(failRes)); err == nil {
			t.Fatal("expected clone failure")
		} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
			t.Fatalf("clone err = %v, want ErrorMemory", err)
		}
		failRes.assertClean(t)

		// Cloned State excludes frozen 64 KiB string, keeps __index intact across poisoned FreezeBootstrap,
		// and enforces exact WithMemoryLimit + WithMemoryResource boundary.
		cloneRes := newTestMemResource("clone", 0)
		s, err := tmpl.NewState(moelua.WithMemoryResource(cloneRes))
		mustOK(t, err)
		if cloneRes.liveBytes >= 64*1024 {
			t.Fatalf("cloneRes.liveBytes=%d includes frozen string", cloneRes.liveBytes)
		}
		exactTotal := s.MemoryStats().Used()
		vals, err := s.DoString(`local t = setmetatable({}, {__index = function() return 42 end}); return t.a, #FROZEN_BIG`)
		if err != nil || len(vals) != 2 || vals[0].Int() != 42 || vals[1].Int() != 65536 {
			t.Fatalf("cloned metamethod/frozen check: vals=%v err=%v", vals, err)
		}
		s.Close()
		cloneRes.assertClean(t)

		limRes := newTestMemResource("limClone", 0)
		if _, err := tmpl.NewState(moelua.WithMemoryResource(limRes), moelua.WithMemoryLimit(exactTotal-1)); err == nil {
			t.Fatal("expected 1B-short clone OOM")
		}
		limRes.assertClean(t)
		s2, err := tmpl.NewState(moelua.WithMemoryResource(limRes), moelua.WithMemoryLimit(exactTotal))
		if err != nil || s2.MemoryStats().Used() != exactTotal {
			t.Fatalf("exact clone budget %d: err=%v used=%d", exactTotal, err, s2.MemoryStats().Used())
		}
		s2.Close()
		limRes.assertClean(t)
	})

	t.Run("buffers_frames_stream_limit_and_replacement", func(t *testing.T) {
		resA, resB := newTestMemResource("A", 0), newTestMemResource("B", 0)
		s, err := moelua.New(moelua.WithLibs(moelua.LibSafe), moelua.WithMemoryResource(resA))
		mustOK(t, err)

		// 1. luaBufBox writes directly into MemoryResource (poisoned Free catches any UAF)
		// and resizebox refusal fails immediately without emergency-GC retry (lauxlib.c:484-500).
		var seenBoxQs int
		resA.onFreeInspect = func(buf []byte) {
			if len(buf) == 65537 {
				seenBoxQs = bytes.Count(buf, []byte{'Q'})
			}
		}
		_, err = s.DoString(`
			local r = string.rep("Q", 65536); assert(#r == 65536 and r:byte(1) == 81 and r:byte(65536) == 81)
			local c = table.concat({string.rep("a", 2048), string.rep("b", 2048)}, "-")
			assert(#c == 4097 and c:byte(2049) == 45)
			local g, n = string.gsub(string.rep("x", 2048), "x", "yz")
			assert(n == 2048 and #g == 4096 and g:sub(1, 4) == "yzyz")
			local p = string.pack("c2048c2048", string.rep("p", 2048), string.rep("q", 2048))
			assert(#p == 4096 and p:byte(1) == 112 and p:byte(4096) == 113)
		`)
		mustOK(t, err)
		resA.onFreeInspect = nil
		if seenBoxQs != 65536 {
			t.Fatalf("luaBufBox working bytes not written to MemoryResource: seenBoxQs=%d", seenBoxQs)
		}
		resA.failSizeOnce = 65537
		_, err = s.DoString(`local h=false; local ok,m=xpcall(function() return string.rep("Q",65536) end, function(e) h=true; return e end); assert(not ok and not h and m=="not enough memory")`)
		mustOK(t, err)
		if resA.failSizeHits != 1 {
			t.Fatalf("resizebox retried: hits=%d, want 1", resA.failSizeHits)
		}
		resA.failSizeOnce = 0

		// 2. Same-resource large-frame grow & GC frame shrink inside Go callbacks leave retired blocks untouched.
		_, err = s.DoString(`
			function f_inner(n) if n==0 then return 1 end return f_inner(n-1)+1 end
			function f_outer(n) if n==0 then return f_grow()+1 end return f_outer(n-1)+1 end
			function f_shrink(n) if n==0 then return do_shrink() end return f_shrink(n-1)+0 end
			a4, b4, c4 = string.rep("a",4096), string.rep("b",4096), string.rep("c",4096)
			function run_fmt() assert(#string.format("%s%s%s", a4, b4, c4) == 12288) end
		`)
		mustOK(t, err)
		fInner, _ := s.GetGlobal("f_inner")
		mustOK(t, s.RegisterFunc1("f_grow", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
			resA.watchRetired = true
			v, err := st.Call1(fInner, moelua.Int(1100))
			resA.watchRetired = false
			return v, err
		}))
		mustOK(t, s.RegisterFunc("do_shrink", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			resA.watchRetired = true
			_, err := st.DoString(`collectgarbage("collect")`)
			resA.watchRetired = false
			return []moelua.Value{moelua.Int(7)}, err
		}))
		mustOK(t, s.StopGC())
		if v, err := s.DoString(`return f_outer(400), f_shrink(300)`); err != nil || len(v) != 2 || v[0].Int() != 1502 || v[1].Int() != 7 {
			t.Fatalf("frame grow/shrink callbacks: vals=%v err=%v", v, err)
		}
		if len(resA.retired) == 0 {
			t.Fatal("expected retired large frame spans")
		}
		for _, b := range resA.retired {
			for i, x := range b {
				if x != 0xDD {
					t.Fatalf("stale write into retired frame block len=%d off=%d got=0x%02x", len(b), i, x)
				}
			}
		}
		resA.retired = nil

		// 3. Interface-field / non-comparable MemoryResource: no panic on repeat swap and direct Realloc via ownerID.
		runFmt, _ := s.GetGlobal("run_fmt")
		ncInner := newTestMemResource("NC", 32*1024)
		nc := ifaceWrapRes{testMemResource: ncInner, Meta: []byte{1}}
		_, err = s.SetMemoryResource(nc)
		mustOK(t, err)
		_, err = s.SetMemoryResource(nc)
		mustOK(t, err)
		_, err = s.Call(runFmt)
		mustOK(t, err)
		if ncInner.reallocs < 3 {
			t.Fatalf("expected direct Realloc on non-comparable resource, got reallocs=%d", ncInner.reallocs)
		}
		_ = s.RestartGC()

		// 4. Mid-gsub cross-resource swap, callback busy guard, and normal vs Close() __gc finalizer swap.
		_, err = s.SetMemoryResource(resB)
		mustOK(t, err)
		var cbErr, normalFinErr, closeFinErr error
		resB.onOp = func(op string) {
			if op == "alloc" && cbErr == nil {
				_, cbErr = s.SetMemoryResource(nil)
			}
		}
		_, err = s.DoString(`assert(#string.rep("m", 40*1024) == 40*1024)`)
		mustOK(t, err)
		resB.onOp = nil
		if !errors.Is(cbErr, moelua.ErrMemoryResourceBusy) {
			t.Fatalf("callback SetMemoryResource = %v, want ErrMemoryResourceBusy", cbErr)
		}
		resFin := newTestMemResource("fin", 0)
		mustOK(t, s.RegisterFunc("swap_to", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			switch k, _ := st.ToString(args[0]); k {
			case "gsub":
				_, err := st.SetMemoryResource(resA)
				sv, _ := st.NewString(strings.Repeat("x", 64))
				return []moelua.Value{sv}, err
			case "normal":
				_, normalFinErr = st.SetMemoryResource(resFin)
			default:
				_, closeFinErr = st.SetMemoryResource(nil)
			}
			return nil, nil
		}))
		_, err = s.DoString(`
			local out, n = string.gsub(string.rep("x", 40), "x", function() return swap_to("gsub") end)
			assert(n == 40 and #out == 40*64)
			do local o = setmetatable({}, {__gc = function() swap_to("normal") end}) end
			collectgarbage("collect")
			keep_close = setmetatable({}, {__gc = function() swap_to("close") end})
			assert(load(string.dump(function(x) return x + 1 end))(41) == 42)
		`)
		mustOK(t, err)
		if normalFinErr != nil || s.MemoryResource() != resFin {
			t.Fatalf("normal __gc swap failed: err=%v", normalFinErr)
		}
		s.Close()
		if !errors.Is(closeFinErr, moelua.ErrMemoryResourceBusy) {
			t.Fatalf("Close() __gc swap = %v, want ErrMemoryResourceBusy", closeFinErr)
		}
		if _, err := s.SetMemoryResource(nil); !errors.Is(err, moelua.ErrStateClosed) || s.MemoryResource() != nil {
			t.Fatalf("closed State resource check: err=%v res=%v", err, s.MemoryResource())
		}
		resA.assertClean(t)
		resB.assertClean(t)
		ncInner.assertClean(t)
		resFin.assertClean(t)

		// 5. Full-budget SetMemoryResource refuses metadata overflow; SetCompiler keeps Temporary accounted.
		vs, err := vm.NewStateWithLibs(vm.LibAll, false, 0, nil)
		mustOK(t, err)
		_ = vs.CollectFull()
		vs.SetMemoryLimit(vs.MemoryStats().Budget())
		if _, err := vs.SetMemoryResource(newTestMemResource("deny", 0)); err == nil || vs.MemoryResource() != nil || vs.MemoryStats().Budget() > vs.MemoryLimit() {
			t.Fatalf("full-budget SetMemoryResource: err=%v active=%v budget=%d limit=%d", err, vs.MemoryResource() != nil, vs.MemoryStats().Budget(), vs.MemoryLimit())
		}
		vs.SetMemoryLimit(0)
		streamRes := newTestMemResource("stream", 0)
		_, err = vs.SetMemoryResource(streamRes)
		mustOK(t, err)
		vs.SetMemoryLimit(vs.MemoryStats().Budget() + 80*1024)
		var compTemp int64
		var innerErr error
		vs.SetCompiler(func(name, src string) (*bytecode.Proto, error) {
			compTemp = vs.MemoryStats().Temporary
			_, innerErr = vs.Intern(strings.Repeat("Z", 40*1024))
			if len(src) != 65536 {
				return nil, fmt.Errorf("bad src len %d", len(src))
			}
			return compiler.Compile(name, "return 1")
		})
		_, err = vs.LoadChunkReader(strings.NewReader("return 1 --"+strings.Repeat("x", 65525)), "=f")
		mustOK(t, err)
		if compTemp < 65536 || innerErr == nil || vs.MemoryStats().Temporary != 0 {
			t.Fatalf("SetCompiler Temporary/limit broken: compTemp=%d innerErr=%v exitTemp=%d", compTemp, innerErr, vs.MemoryStats().Temporary)
		}
		vs.Close()
		streamRes.assertClean(t)
	})

	t.Run("emergency_gc_recovery_and_concurrency", func(t *testing.T) {
		resA, resB := newTestMemResource("A", 0), newTestMemResource("B", 128*1024)
		s, err := moelua.New(moelua.WithLibs(moelua.LibSafe), moelua.WithMemoryResource(resA))
		mustOK(t, err)
		_, err = s.DoString(`keep = { tag = "alive", payload = string.rep("K", 40*1024) }`)
		mustOK(t, err)
		_, err = s.SetMemoryResource(resB)
		mustOK(t, err)
		_, err = s.DoString(`
			for i = 1, 4 do local d = string.rep("d", 48*1024); assert(#d == 48*1024) end
			local tbl = {}; for i = 1, 400 do tbl[i] = i end; assert(tbl[400] == 400)
			assert(coroutine.wrap(function() return 7 end)() == 7)
			local n = 0; for _ in string.gmatch("a b c", "%a") do n = n + 1 end; assert(n == 3)
			local h = false; local ok, msg = xpcall(function() return string.rep("X", 256*1024) end, function(e) h = true; return e end)
			assert(not ok and not h and msg == "not enough memory" and keep.tag == "alive")
		`)
		mustOK(t, err)
		_, err = s.SetMemoryResource(nil)
		mustOK(t, err)
		_, err = s.DoString(`assert(#string.rep("Y", 256*1024) == 256*1024 and keep.tag == "alive")`)
		mustOK(t, err)
		s.Close()
		resA.assertClean(t)
		resB.assertClean(t)

		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			_, err := s.DoString(`function work(n) local t={} for i=1,n do t[i]=string.rep("v",200)..i end return #t end`)
			return err
		}, moelua.WithLibs(moelua.LibSafe))
		mustOK(t, err)
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for w := range 8 {
			wg.Go(func() {
				r1, r2 := newTestMemResource("r1", 0), newTestMemResource("r2", 256*1024)
				runWorker := func() error {
					st, err := tmpl.NewState(moelua.WithMemoryResource(r1))
					if err != nil {
						return err
					}
					defer st.Close()
					if _, err := st.DoString(`assert(work(50) == 50)`); err != nil {
						return err
					}
					if _, err := st.SetMemoryResource(r2); err != nil {
						return err
					}
					_, err = st.DoString(`assert(work(50) == 50); local ok, m = pcall(function() return string.rep("Z", 512*1024) end); assert(not ok and m == "not enough memory")`)
					return err
				}
				if err := runWorker(); err != nil {
					errCh <- err
					return
				}
				if len(r1.live) != 0 || r1.badFrees != 0 || len(r2.live) != 0 || r2.badFrees != 0 {
					errCh <- fmt.Errorf("worker %d leak: r1=%d/%d r2=%d/%d", w, len(r1.live), r1.badFrees, len(r2.live), r2.badFrees)
				}
			})
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}
