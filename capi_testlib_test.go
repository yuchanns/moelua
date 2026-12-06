package moelua_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yuchanns/moelua"
)

// TestLibStats tracks black-box host resource counts observed by InstallTestLib.
type TestLibStats struct {
	ExtAllocated atomic.Int64
	ExtReleased  atomic.Int64
}

// InstallTestLib installs a Go-implemented `T` global library built strictly on public
// `package moelua` APIs (zero internal imports and zero escape-hatch calls).
// It unlocks unmodified PUC-Rio Lua 5.5.1 `third_party/lua/testes/strings.lua`
// (`T.externstr`, `T.externKstr`, `T.testC` pushfstring) and exposes additional
// Go-style T primitives for black-box conformance tests.
func InstallTestLib(s *moelua.State) (*TestLibStats, error) {
	stats := &TestLibStats{}

	// Weak-value cache mapping integer ID -> userdata for T.pushuserdata / T.udataval.
	udCache, err := s.NewTable(0, 8)
	if err != nil {
		return nil, err
	}
	udCacheMT, err := s.NewTable(0, 1)
	if err != nil {
		return nil, err
	}
	vMode, err := s.String("v")
	if err != nil {
		return nil, err
	}
	if err := udCacheMT.SetString("__mode", vMode); err != nil {
		return nil, err
	}
	if err := udCache.SetMetatable(udCacheMT); err != nil {
		return nil, err
	}
	if err := s.Registry().SetString("moelua.T.udcache", udCache.Value()); err != nil {
		return nil, err
	}

	type pushedUD struct{ id int64 }

	var allocCount atomic.Int64
	var allocLimit atomic.Int64

	tLib, err := s.NewLib([]moelua.FuncEntry{
		{Name: "externstr", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			b, err := st.CheckBytes(args, 1)
			if err != nil {
				return nil, err
			}
			// Own a fresh copy so external string buffer is independent of Lua Arena.
			owned := append([]byte(nil), b...)
			stats.ExtAllocated.Add(1)
			v, err := st.ExternalString(owned, func() {
				stats.ExtReleased.Add(1)
			})
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "externKstr", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			str, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			v, err := st.ExternalStringReadOnly(strings.Clone(str), nil)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "testC", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			code, err := st.CheckString(args, 1)
			if err != nil {
				return nil, err
			}
			switch code {
			case "pushfstringI; return *":
				fmtStr, err := st.CheckString(args, 2)
				if err != nil {
					return nil, err
				}
				n, ok := st.ToInteger(args[2])
				if !ok {
					if f, fok := st.ToNumber(args[2]); fok {
						n = int64(f)
					} else {
						return nil, st.TypeError(3, "number")
					}
				}
				res, err := st.PushFString(fmtStr, int(n))
				if err != nil {
					return nil, err
				}
				return []moelua.Value{args[0], args[1], args[2], res}, nil
			case "pushfstringS; return *":
				fmtStr, err := st.CheckString(args, 2)
				if err != nil {
					return nil, err
				}
				sArg, err := st.CheckString(args, 3)
				if err != nil {
					return nil, err
				}
				res, err := st.PushFString(fmtStr, sArg)
				if err != nil {
					return nil, err
				}
				return []moelua.Value{args[0], args[1], args[2], res}, nil
			case "pushfstringP; return *":
				fmtStr, err := st.CheckString(args, 2)
				if err != nil {
					return nil, err
				}
				arg3 := moelua.Nil()
				if len(args) >= 3 {
					arg3 = args[2]
				}
				res, err := st.PushFString(fmtStr, arg3)
				if err != nil {
					return nil, err
				}
				return []moelua.Value{args[0], args[1], arg3, res}, nil
			default:
				return nil, st.Errorf("unsupported Go T.testC instruction: %s", code)
			}
		}},
		{Name: "newuserdata", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			sz, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			nuv, err := st.OptInt(args, 2, 1)
			if err != nil {
				return nil, err
			}
			u, _, err := st.NewUserdataBytes(int(sz), int(nuv))
			if err != nil {
				return nil, err
			}
			return []moelua.Value{u}, nil
		}},
		{Name: "pushuserdata", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			id, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			cache := st.TableOf(st.Registry().GetString("moelua.T.udcache"))
			if existing := cache.GetInt(id); !existing.IsNil() {
				return []moelua.Value{existing}, nil
			}
			u, err := st.NewUserdata(new(pushedUD{id: id}), 1)
			if err != nil {
				return nil, err
			}
			if err := cache.SetInt(id, u); err != nil {
				return nil, err
			}
			return []moelua.Value{u}, nil
		}},
		{Name: "udataval", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			v, err := st.CheckAny(args, 1)
			if err != nil {
				return nil, err
			}
			if p, ok := st.Userdata[*pushedUD](v); ok {
				return []moelua.Value{moelua.Int(p.id)}, nil
			}
			if ptr, ok := v.LightUserdata(); ok {
				return []moelua.Value{moelua.Int(int64(ptr))}, nil
			}
			return []moelua.Value{moelua.Int(0)}, nil
		}},
		{Name: "getuservalue", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			u, err := st.CheckAny(args, 1)
			if err != nil {
				return nil, err
			}
			n, err := st.OptInt(args, 2, 1)
			if err != nil {
				return nil, err
			}
			val, ok := st.GetUserValue(u, int(n))
			if !ok {
				return []moelua.Value{moelua.Nil(), moelua.Bool(false)}, nil
			}
			return []moelua.Value{val, moelua.Bool(true)}, nil
		}},
		{Name: "setuservalue", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			u, err := st.CheckAny(args, 1)
			if err != nil {
				return nil, err
			}
			val, err := st.CheckAny(args, 2)
			if err != nil {
				return nil, err
			}
			n, err := st.OptInt(args, 3, 1)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Bool(st.SetUserValue(u, int(n), val))}, nil
		}},
		{Name: "totalmem", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if len(args) >= 1 && !args[0].IsNil() {
				lim, err := st.CheckInt(args, 1)
				if err != nil {
					return nil, err
				}
				st.SetMemoryLimit(lim)
			}
			return []moelua.Value{moelua.Int(st.MemoryUsage())}, nil
		}},
		{Name: "alloccount", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if len(args) == 0 || args[0].IsNil() {
				allocLimit.Store(0)
				st.SetAllocHook(nil)
				return []moelua.Value{moelua.Int(allocCount.Load())}, nil
			}
			lim, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			allocCount.Store(0)
			allocLimit.Store(lim)
			st.SetAllocHook(func(oldB, newB int64) bool {
				if newB <= oldB {
					return true
				}
				n := allocCount.Add(1)
				l := allocLimit.Load()
				return l <= 0 || n <= l
			})
			return []moelua.Value{moelua.Int(0)}, nil
		}},
		{Name: "gcstate", Func: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			mode := "incremental"
			if st.GCMode() == moelua.GCModeGenerational {
				mode = "generational"
			}
			running := "stopped"
			if st.GCIsRunning() {
				running = "running"
			}
			modeV, err := st.String(mode)
			if err != nil {
				return nil, err
			}
			runV, err := st.String(running)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{modeV, runV}, nil
		}},
		{Name: "makeCclosure", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			upvals := make([]moelua.Value, 0, len(args))
			upvals = append(upvals, fn)
			upvals = append(upvals, args[1:]...)
			cl, err := st.NewFunc("T.Cclosure", func(cur *moelua.State, callArgs []moelua.Value) ([]moelua.Value, error) {
				target := cur.ClosureUpvalue(1)
				merged := make([]moelua.Value, 0, len(callArgs)+len(upvals)-1)
				for i := 2; i <= len(upvals); i++ {
					merged = append(merged, cur.ClosureUpvalue(i))
				}
				merged = append(merged, callArgs...)
				return cur.Call(target, merged...)
			}, upvals...)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{cl}, nil
		}},
		{Name: "makeContWrapper", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			msgh := moelua.Nil()
			if len(args) >= 2 && !args[1].IsNil() {
				msgh = args[1]
			}
			cl, err := st.NewFunc("T.contWrapper", func(cur *moelua.State, callArgs []moelua.Value) ([]moelua.Value, error) {
				f := cur.ClosureUpvalue(1)
				mh := cur.ClosureUpvalue(2)
				if !mh.IsNil() {
					return cur.PCallCont(f, mh, callArgs, func(_ *moelua.State, status moelua.ErrorKind, res ...moelua.Value) ([]moelua.Value, error) {
						ok := status == moelua.ErrOK || status == moelua.ErrYield
						return append([]moelua.Value{moelua.Bool(ok)}, res...), nil
					})
				}
				return cur.CallCont(f, callArgs, func(_ *moelua.State, _ moelua.ErrorKind, res ...moelua.Value) ([]moelua.Value, error) {
					return res, nil
				})
			}, fn, msgh)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{cl}, nil
		}},
		{Name: "upvalueid", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			fn, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			id, ok := st.UpvalueID(fn, int(n))
			if !ok {
				return []moelua.Value{moelua.Nil()}, nil
			}
			return []moelua.Value{moelua.LightUserdata(id)}, nil
		}},
		{Name: "upvaluejoin", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			f1, err := st.CheckType(args, 1, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n1, err := st.CheckInt(args, 2)
			if err != nil {
				return nil, err
			}
			f2, err := st.CheckType(args, 3, moelua.TypeFunction)
			if err != nil {
				return nil, err
			}
			n2, err := st.CheckInt(args, 4)
			if err != nil {
				return nil, err
			}
			return []moelua.Value{moelua.Bool(st.UpvalueJoin(f1, int(n1), f2, int(n2)))}, nil
		}},
		{Name: "d2s", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			f, err := st.CheckNumber(args, 1)
			if err != nil {
				return nil, err
			}
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], math.Float64bits(f))
			v, err := st.Bytes(b[:])
			if err != nil {
				return nil, err
			}
			return []moelua.Value{v}, nil
		}},
		{Name: "s2d", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			b, err := st.CheckBytes(args, 1)
			if err != nil {
				return nil, err
			}
			if len(b) < 8 {
				return nil, st.ArgError(1, "need at least 8 bytes")
			}
			f := math.Float64frombits(binary.LittleEndian.Uint64(b[:8]))
			return []moelua.Value{moelua.Float(f)}, nil
		}},
		{Name: "int2fb", Func: func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			n, err := st.CheckInt(args, 1)
			if err != nil {
				return nil, err
			}
			x := uint64(n)
			if x < 8 {
				return []moelua.Value{moelua.Int(int64(x))}, nil
			}
			e := uint64(0)
			for x >= (8 << 4) {
				x = (x + 0xf) >> 4
				e += 4
			}
			for x >= (8 << 1) {
				x = (x + 1) >> 1
				e++
			}
			return []moelua.Value{moelua.Int(int64(((e + 1) << 3) | (x - 8)))}, nil
		}},
		{Name: "testlib", Func: func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			sub, err := st.NewLib([]moelua.FuncEntry{
				{Name: "ping", Func: func(cur *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
					v, err := cur.String("pong")
					if err != nil {
						return nil, err
					}
					return []moelua.Value{v}, nil
				}},
			})
			if err != nil {
				return nil, err
			}
			return []moelua.Value{sub.Value()}, nil
		}},
	})
	if err != nil {
		return nil, err
	}
	if err := s.SetGlobal("T", tLib.Value()); err != nil {
		return nil, err
	}
	return stats, nil
}

func TestOfficialStringsLuaWithGoT(t *testing.T) {
	scriptPath := filepath.Join("third_party", "lua", "testes", "strings.lua")
	src, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read %s: %v", scriptPath, err)
	}

	var out bytes.Buffer
	s := moelua.New(moelua.WithOutput(&out))
	stats, err := InstallTestLib(s)
	if err != nil {
		s.Close()
		t.Fatalf("InstallTestLib failed: %v", err)
	}

	if _, err := s.DoBytes("@"+scriptPath, src); err != nil {
		s.Close()
		t.Fatalf("official strings.lua with Go T failed: %v\noutput:\n%s", err, out.String())
	}

	output := out.String()
	if !strings.Contains(output, "testing 'pushfstring'") {
		s.Close()
		t.Fatalf("strings.lua did not run pushfstring T section:\n%s", output)
	}
	if !strings.Contains(output, "testing external strings") {
		s.Close()
		t.Fatalf("strings.lua did not run external strings T section:\n%s", output)
	}
	if strings.Contains(output, "skipping") {
		s.Close()
		t.Fatalf("strings.lua unexpectedly skipped a T section:\n%s", output)
	}
	if !strings.Contains(output, "OK") {
		s.Close()
		t.Fatalf("strings.lua did not print OK:\n%s", output)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("State.Close() failed: %v", err)
	}
	if alloc, rel := stats.ExtAllocated.Load(), stats.ExtReleased.Load(); alloc == 0 || alloc != rel {
		t.Fatalf("external string leak/mismatch after strings.lua: allocated=%d released=%d", alloc, rel)
	}
}

func TestInstallTestLibPrimitives(t *testing.T) {
	s := moelua.New()
	defer s.Close()

	stats, err := InstallTestLib(s)
	if err != nil {
		t.Fatalf("InstallTestLib failed: %v", err)
	}

	res, err := s.DoString(`
		-- newuserdata + getuservalue / setuservalue.
		local u = T.newuserdata(32, 3)
		assert(T.setuservalue(u, "uv1", 1))
		assert(T.setuservalue(u, {k = 9}, 3))
		local v1, ok1 = T.getuservalue(u, 1)
		local v3, ok3 = T.getuservalue(u, 3)
		local v4, ok4 = T.getuservalue(u, 4)
		assert(ok1 and v1 == "uv1" and ok3 and v3.k == 9 and not ok4 and v4 == nil)

		-- pushuserdata / udataval weak cache identity.
		local p1 = T.pushuserdata(12345)
		local p2 = T.pushuserdata(12345)
		assert(p1 == p2 and T.udataval(p1) == 12345)

		-- totalmem + gcstate + alloccount.
		assert(T.totalmem() > 0)
		local m, r = T.gcstate()
		assert(m == "incremental" and r == "running")
		T.alloccount(2)
		local okOOM = pcall(function()
			local t = {}
			for i = 1, 200 do t[i] = string.rep("x", 100) .. i end
		end)
		T.alloccount(nil)
		assert(not okOOM)

		-- makeCclosure + upvalueid / upvaluejoin.
		local cc = T.makeCclosure(function(a, b, c) return a + b + c end, 10, 20)
		assert(cc(12) == 42)
		local function mk(x) return function() return x end end
		local f1, f2 = mk(1), mk(2)
		assert(T.upvalueid(f1, 1) ~= T.upvalueid(f2, 1))
		assert(T.upvaluejoin(f2, 1, f1, 1))
		assert(T.upvalueid(f1, 1) == T.upvalueid(f2, 1) and f2() == 1)

		-- makeContWrapper across coroutine yield and pcall error.
		local cw = T.makeContWrapper(function(x)
			local y = coroutine.yield(x + 1)
			return y * 2
		end)
		local co = coroutine.create(function() return cw(5) end)
		local o1, y1 = coroutine.resume(co)
		assert(o1 and y1 == 6)
		local o2, y2 = coroutine.resume(co, 21)
		assert(o2 and y2 == 42)

		local pcw = T.makeContWrapper(function()
			coroutine.yield("step")
			error("boom", 0)
		end, function(e) return "caught:" .. tostring(e) end)
		local co2 = coroutine.create(function() return pcw() end)
		local p1, pv1 = coroutine.resume(co2)
		assert(p1 and pv1 == "step")
		local p2, okCall, msg = coroutine.resume(co2)
		assert(p2 and not okCall and msg == "caught:boom", tostring(msg))

		-- d2s / s2d / int2fb / testlib.
		local raw = T.d2s(3.141592653589793)
		assert(#raw == 8 and T.s2d(raw) == 3.141592653589793)
		assert(T.int2fb(0) == 0 and T.int2fb(7) == 7 and T.int2fb(8) == 8 and T.int2fb(16) == 16)
		assert(T.testlib().ping() == "pong")

		-- externstr / externKstr.
		local es = T.externstr(string.rep("z", 80))
		local ks = T.externKstr(string.rep("z", 80))
		assert(es == ks and #es == 80)
		return "T-ok"
	`)
	if err != nil {
		t.Fatalf("InstallTestLib primitives failed: %v", err)
	}
	if len(res) != 1 || s.FormatValue(res[0]) != "T-ok" {
		t.Fatalf("unexpected result: %v", res)
	}
	s.GCCollect()
	s.GCCollect()
	if stats.ExtAllocated.Load() != stats.ExtReleased.Load() {
		t.Fatalf("external string not collected: alloc=%d rel=%d", stats.ExtAllocated.Load(), stats.ExtReleased.Load())
	}
}
