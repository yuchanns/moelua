package moelua_test

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/yuchanns/moelua"
)

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestHostHookYieldCountInterleavedCoroutines mirrors PUC-Rio third_party/lua/testes/coroutine.lua:597-627.
func TestHostHookYieldCountInterleavedCoroutines(t *testing.T) {
	for _, useJIT := range []bool{false, true} {
		name := "noJIT"
		if useJIT {
			name = "JIT"
		}
		t.Run(name, func(t *testing.T) {
			var opts []moelua.Option
			if useJIT {
				opts = append(opts, moelua.WithJIT())
			}
			s := mustNewState(t, opts...)
			defer s.Close()

			if err := s.RegisterFunc("set_yield_hook", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				count := int(args[0].Int())
				return nil, st.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, _ int) error {
					return moelua.ErrHookYield
				}, moelua.HookMaskCount, count)
			}); err != nil {
				t.Fatal(err)
			}

			res, err := s.DoString(`
				local turn
				local function fact(t, x)
					assert(turn == t)
					if x == 0 then return 1
					else return x * fact(t, x - 1)
					end
				end

				local A, B = 0, 0
				local x = coroutine.create(function()
					set_yield_hook(2)
					A = fact("A", 6)
				end)
				local y = coroutine.create(function()
					set_yield_hook(3)
					B = fact("B", 7)
				end)

				local steps = 0
				while A == 0 or B == 0 do
					steps = steps + 1
					if A == 0 then
						turn = "A"
						local ok, err = coroutine.resume(x)
						assert(ok, err)
					end
					if B == 0 then
						turn = "B"
						local ok, err = coroutine.resume(y)
						assert(ok, err)
					end
					local tbx = debug.traceback(x)
					local tby = debug.traceback(y)
					assert(not tbx:find("in field 'yield'", 1, true), tbx)
					assert(not tby:find("in field 'yield'", 1, true), tby)
				end
				assert(B // A == 7)
				return A, B, steps
			`)
			if err != nil {
				t.Fatalf("interleaved count hook yield failed: %v", err)
			}
			if len(res) != 3 || res[0].Int() != 720 || res[1].Int() != 5040 || res[2].Int() < 10 {
				t.Fatalf("unexpected results: %v", res)
			}

			// Verbatim #92 extra/hook.lua acceptance case (kept at line 1 / col 1).
			const extraHookLua = "" +
				"local function rec(n)\n" +
				"    assert(n >= 0)\n" +
				"    if n == 0 then return 42 end\n" +
				"    return 1 + rec(n-1)\n" +
				"end\n" +
				"local x = coroutine.create(function()\n" +
				"    set_yield_hook(2)\n" +
				"    local v = rec(6)\n" +
				"    return v-6\n" +
				"end)\n" +
				"repeat\n" +
				"    local ok, v = coroutine.resume(x)\n" +
				"    assert(ok, v)\n" +
				"    if coroutine.status(x) == \"dead\" then return v end\n" +
				"    collectgarbage(\"collect\")\n" +
				"until false\n"
			res, err = s.DoString(extraHookLua)
			if err != nil {
				t.Fatalf("extra/hook.lua failed: %v", err)
			}
			if len(res) != 1 || !res[0].IsInt() || res[0].Int() != 42 {
				t.Fatalf("extra/hook.lua returned %v, want [42]", res)
			}

			// Dynamic-top chain (OP_SETLIST vB=0, OP_CALL B=0, OP_TAILCALL B=0, OP_RETURN B=0)
			// under count=1 hook yields with full GC on every suspension.
			_, err = s.DoString(`
				local function pass(...) return ... end
				local function tail(...) return pass(...) end
				for _, n in ipairs({0, 100}) do
					local a = {}
					for i = 1, n do a[i] = {i} end
					local co = coroutine.create(function()
						set_yield_hook(1)
						local list = {table.unpack(a)}
						return table.pack(tail(table.unpack(list)))
					end)
					local steps = 0
					while true do
						local ok, r = coroutine.resume(co)
						assert(ok, r)
						if coroutine.status(co) == "dead" then
							assert(steps > 0 and r.n == n, "n=" .. n .. " got " .. tostring(r.n))
							for i = 1, n do assert(r[i] == a[i]) end
							break
						end
						steps = steps + 1
						collectgarbage("collect")
					end
				end
			`)
			if err != nil {
				t.Fatalf("dynamic-top full-GC hook yield failed: %v", err)
			}
		})
	}
}

// TestHostHookYieldMultretAndPerturbedStack mirrors PUC-Rio third_party/lua/testes/coroutine.lua:629-649.
func TestHostHookYieldMultretAndPerturbedStack(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	perturbFn, err := s.DoString(`return function(x) local y = x + 1; return y, y + 1, y + 2 end`)
	if err != nil {
		t.Fatal(err)
	}
	perturbPin, err := s.Pin(perturbFn[0])
	if err != nil {
		t.Fatal(err)
	}
	defer perturbPin.Release()

	if err := s.RegisterFunc("set_step1_hook", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, st.SetHostHook(func(hs *moelua.State, _ moelua.HookEvent, _ int) error {
			// Call a Lua function from inside the host hook to actively perturb the stack
			// and verify th.top is preserved across MULTRET instructions like {table.unpack(a)}.
			if _, cerr := hs.Call(perturbPin.Value(), moelua.Int(10)); cerr != nil {
				return cerr
			}
			return moelua.ErrHookYield
		}, moelua.HookMaskCount, 1)
	}); err != nil {
		t.Fatal(err)
	}

	_, err = s.DoString(`
		local done
		local function test(n)
			done = false
			return coroutine.wrap(function()
				local a = {}
				for i = 1, n do a[i] = i end
				set_step1_hook()
				local a1 = {table.unpack(a)}
				assert(#a1 == n, "expected " .. n .. " got " .. #a1)
				for i = 1, n do assert(a1[i] == i) end
				done = true
			end)
		end
		local co = test(0); while not done do co(30) end
		co = test(1); while not done do co(20, 10) end
		co = test(3); while not done do co() end
		co = test(100); while not done do co("ignored", 1, 2, 3) end
	`)
	if err != nil {
		t.Fatalf("multret stack preservation under count=1 hook yield failed: %v", err)
	}
}

// TestHostHookYieldLineByLineAndCount mirrors PUC-Rio third_party/lua/testes/coroutine.lua:651-686.
func TestHostHookYieldLineByLineAndCount(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	if err := s.RegisterFunc("set_line_hook", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, st.SetHostHook(func(hs *moelua.State, ev moelua.HookEvent, line int) error {
			if ev == moelua.HookLine {
				if err := hs.SetGlobal("X", moelua.Int(int64(line))); err != nil {
					return err
				}
				return moelua.ErrHookYield
			}
			return nil
		}, moelua.HookMaskLine, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("set_count_hook", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		n := int(args[0].Int())
		return nil, st.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
			if ev == moelua.HookCount {
				return moelua.ErrHookYield
			}
			return nil
		}, moelua.HookMaskCount, n)
	}); err != nil {
		t.Fatal(err)
	}

	_, err := s.DoString(`
		local line = debug.getinfo(1, "l").currentline + 2
		local function foo()
			local x = 10
			x = x + 10
			_G.XX = x
		end

		-- Line hook yielding before each line executes.
		local co = coroutine.wrap(function()
			set_line_hook(); foo(); return 10
		end)
		_G.XX = nil
		_G.X = nil; assert(co() == nil); assert(_G.X == line, "got " .. tostring(_G.X) .. " want " .. line)
		_G.X = nil; assert(co() == nil); assert(_G.X == line + 1)
		_G.X = nil; assert(co() == nil); assert(_G.X == line + 2 and _G.XX == nil)
		_G.X = nil; assert(co() == nil); assert(_G.X == line + 3 and _G.XX == 20)
		assert(co() == 10)

		-- Count=1 hook.
		co = coroutine.wrap(function()
			set_count_hook(1); foo(); return 10
		end)
		_G.XX = nil
		local c = 0
		repeat c = c + 1; local a = co() until a == 10
		assert(_G.XX == 20 and c >= 5)

		-- Count=2 hook.
		co = coroutine.wrap(function()
			set_count_hook(2); foo(); return 10
		end)
		_G.XX = nil
		c = 0
		repeat c = c + 1; local a = co() until a == 10
		assert(_G.XX == 20 and c >= 5)
	`)
	if err != nil {
		t.Fatalf("line/count hook stepping failed: %v", err)
	}
}

// TestHostHookYieldDebugInspectSuspendedCoroutine mirrors PUC-Rio third_party/lua/testes/coroutine.lua:688-710.
func TestHostHookYieldDebugInspectSuspendedCoroutine(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	if err := s.RegisterFunc("set_line_yield", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, st.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
			if ev == moelua.HookLine {
				return moelua.ErrHookYield
			}
			return nil
		}, moelua.HookMaskLine, 0)
	}); err != nil {
		t.Fatal(err)
	}

	_, err := s.DoString(`
		local c = coroutine.create(function(a, ...)
			set_line_yield()
			local b = a
			return ...
		end)

		local ok = coroutine.resume(c, 1, 2, 3)
		assert(ok)
		local n, v = debug.getlocal(c, 0, 1)
		assert(n == "a" and v == 1, "local 1: " .. tostring(n) .. "=" .. tostring(v))
		assert(debug.getlocal(c, 0, 2) ~= "b")
		assert(debug.setlocal(c, 0, 1, 10))
		local info = debug.getinfo(c, 0)
		assert(info.currentline == info.linedefined + 2, "line=" .. tostring(info.currentline) .. " def=" .. tostring(info.linedefined))
		assert(not debug.getinfo(c, 1), "expected no synthetic yield frame above level 0")

		assert(coroutine.resume(c))
		local n2, v2 = debug.getlocal(c, 0, 2)
		assert(n2 == "(vararg table)" and v2 == nil, "local 2: " .. tostring(n2) .. "=" .. tostring(v2))
		local n3, v3 = debug.getlocal(c, 0, 3)
		assert(n3 == "b" and v3 == 10, "local 3: " .. tostring(n3) .. "=" .. tostring(v3))

		local r = {coroutine.resume(c)}
		assert(r[1] == true and r[2] == 2 and r[3] == 3 and r[4] == nil)
	`)
	if err != nil {
		t.Fatalf("debug inspection on hook-suspended coroutine failed: %v", err)
	}
}

// TestHostHookRemoteDebuggerPatternAndPCallYield verifies calling a Lua callback from
// inside a Go host hook without adding an extra frame (so debug.getinfo(2)/getlocal(2)
// inspect the interrupted frame directly), yielding through pcall/xpcall/metamethods,
// disabling hooks while suspended, and closing a hook-suspended coroutine with <close>.
func TestHostHookRemoteDebuggerPatternAndPCallYield(t *testing.T) {
	for _, useJIT := range []bool{false, true} {
		name := "noJIT"
		if useJIT {
			name = "JIT"
		}
		t.Run(name, func(t *testing.T) {
			var opts []moelua.Option
			if useJIT {
				opts = append(opts, moelua.WithJIT())
			}
			s := mustNewState(t, opts...)
			defer s.Close()

			var cbHandle *moelua.Handle
			defer func() {
				if cbHandle != nil {
					cbHandle.Release()
				}
			}()

			if err := s.RegisterFunc("install_debugger_hook", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				if cbHandle != nil {
					cbHandle.Release()
					cbHandle = nil
				}
				if len(args) == 0 || args[0].IsNil() {
					return nil, st.SetHostHook(nil, 0, 0)
				}
				var perr error
				cbHandle, perr = st.Pin(args[0])
				if perr != nil {
					return nil, perr
				}
				return nil, st.SetHostHook(func(hs *moelua.State, ev moelua.HookEvent, line int) error {
					eventValue, err := hs.NewString(ev.String())
					if err != nil {
						return err
					}
					res, cerr := hs.Call1(cbHandle.Value(), eventValue, moelua.Int(int64(line)))
					if cerr != nil {
						return cerr
					}
					if res.IsTrue() {
						return moelua.ErrHookYield
					}
					return nil
				}, moelua.HookMaskLine, 0)
			}); err != nil {
				t.Fatal(err)
			}

			// 1. Direct frame inspection (level 2 == interrupted Lua frame) + yield inside pcall & __add.
			fn, err := s.DoString(`
				local mt = {
					__add = function(a, b)
						local sum = a.v + b.v
						return sum * 2
					end
				}
				return function()
					local target = 21
					local ok, ans = pcall(function()
						local a = setmetatable({v = target}, mt)
						local b = setmetatable({v = 9}, mt)
						return a + b
					end)
					return ok, ans, target
				end
			`)
			if err != nil {
				t.Fatal(err)
			}
			co, err := s.NewThread(fn[0])
			if err != nil {
				t.Fatal(err)
			}
			coPin, err := s.Pin(co.Value())
			if err != nil {
				t.Fatal(err)
			}
			defer coPin.Release()

			var seenLines []int
			pausedAtAdd := false
			cb, err := s.DoString(`
				return function(ev, line)
					local info = debug.getinfo(2, "nlS")
					-- Look for local 'sum' inside __add and mutate it from 30 -> 50, then pause.
					for i = 1, 8 do
						local k, v = debug.getlocal(2, i)
						if not k then break end
						if k == "sum" and v == 30 then
							debug.setlocal(2, i, 50)
							_G.CAPTURED_LINE = info.currentline
							return true
						end
					end
					return false
				end
			`)
			if err != nil {
				t.Fatal(err)
			}
			cbPin, err := s.Pin(cb[0])
			if err != nil {
				t.Fatal(err)
			}
			defer cbPin.Release()

			mustOK(t, co.SetHostHook(func(hs *moelua.State, ev moelua.HookEvent, line int) error {
				seenLines = append(seenLines, line)
				eventValue, err := hs.NewString(ev.String())
				if err != nil {
					return err
				}
				res, cerr := hs.Call1(cbPin.Value(), eventValue, moelua.Int(int64(line)))
				if cerr != nil {
					return cerr
				}
				if res.IsTrue() {
					pausedAtAdd = true
					return moelua.ErrHookYield
				}
				return nil
			}, moelua.HookMaskLine, 0))

			// First resume must pause inside __add (inside pcall) with 0 yielded values.
			res, yielded, err := co.Resume()
			if err != nil {
				t.Fatalf("first resume error: %v", err)
			}
			if !yielded || len(res) != 0 || !pausedAtAdd {
				t.Fatalf("expected hook yield inside __add: yielded=%v res=%v paused=%v lines=%v", yielded, res, pausedAtAdd, seenLines)
			}
			if co.StatusString() != "suspended" {
				t.Fatalf("expected suspended status, got %q", co.StatusString())
			}
			capturedLine, err := s.GetGlobal("CAPTURED_LINE")
			if err != nil {
				t.Fatal(err)
			}
			if capturedLine.Int() <= 0 {
				t.Fatalf("expected debug.getinfo(2) currentline > 0, got %v", capturedLine)
			}

			// Disable hook while suspended, then resume to completion (must NOT stall or re-fire).
			mustOK(t, co.SetHostHook(nil, 0, 0))
			res, yielded, err = co.Resume(moelua.Int(999)) // extra arg must be discarded
			if err != nil {
				t.Fatalf("second resume error: %v", err)
			}
			if yielded {
				t.Fatalf("expected coroutine to finish after clearing hook")
			}
			// Mutated sum = 50 -> sum * 2 = 100.
			if len(res) != 3 || !res[0].IsTrue() || res[1].Int() != 100 || res[2].Int() != 21 {
				t.Fatalf("unexpected completion values: %v", res)
			}

			// 2. Closing a hook-suspended coroutine executes <close> variables cleanly.
			closeFn, err := s.DoString(`
				CLOSED = false
				INITED = false
				return function()
					local _ <close> = setmetatable({}, {
						__close = function() CLOSED = true end
					})
					INITED = true
					local x = 1
					local y = x + 1
					return y
				end
			`)
			if err != nil {
				t.Fatal(err)
			}
			co2, err := s.NewThread(closeFn[0])
			if err != nil {
				t.Fatal(err)
			}
			mustOK(t, co2.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
				if ev == moelua.HookLine {
					return moelua.ErrHookYield
				}
				return nil
			}, moelua.HookMaskLine, 0))

			// Step line-by-line until `<close>` has been initialized (INITED == true), then close while hook-suspended.
			for range 10 {
				_, y, rerr := co2.Resume()
				if rerr != nil || !y {
					t.Fatalf("expected suspended step before close: y=%v err=%v", y, rerr)
				}
				initialized, err := s.GetGlobal("INITED")
				if err != nil {
					t.Fatal(err)
				}
				if initialized.IsTrue() {
					break
				}
			}
			initialized, err := s.GetGlobal("INITED")
			if err != nil {
				t.Fatal(err)
			}
			if !initialized.IsTrue() {
				t.Fatalf("coroutine did not reach INITED=true before closing")
			}
			// Clear the debugger hook before closing so __close runs cleanly without yielding.
			mustOK(t, co2.SetHostHook(nil, 0, 0))
			if err := co2.Close(); err != nil {
				t.Fatalf("co2.Close failed: %v", err)
			}
			closed, err := s.GetGlobal("CLOSED")
			if err != nil {
				t.Fatal(err)
			}
			if co2.StatusString() != "dead" || !closed.IsTrue() {
				t.Fatalf("expected dead coroutine with CLOSED=true, got status=%q CLOSED=%v",
					co2.StatusString(), closed)
			}

			// 3. Closing a hook-suspended coroutine while a yielding hook remains active rejects
			// yielding inside __close (matching PUC-Rio lua_closethread -> luaD_callnoyield).
			co3, err := s.NewThread(closeFn[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetGlobal("INITED", moelua.Bool(false)); err != nil {
				t.Fatal(err)
			}
			mustOK(t, co3.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
				if ev == moelua.HookLine {
					return moelua.ErrHookYield
				}
				return nil
			}, moelua.HookMaskLine, 0))
			for range 10 {
				_, y, rerr := co3.Resume()
				if rerr != nil || !y {
					t.Fatalf("expected suspended step before close: y=%v err=%v", y, rerr)
				}
				initialized, err := s.GetGlobal("INITED")
				if err != nil {
					t.Fatal(err)
				}
				if initialized.IsTrue() {
					break
				}
			}
			if cerr := co3.Close(); cerr == nil || !strings.Contains(cerr.Error(), "C-call boundary") {
				t.Fatalf("expected C-call boundary error when hook yields inside __close, got %v", cerr)
			}
		})
	}
}

// TestHostHookPUCComplianceAndLifecycle verifies PUC-Rio Lua 5.5.1 rules:
//   - Pure Lua debug.sethook still forbids coroutine.yield.
//   - ErrHookYield on call/tailcall/return hooks, main thread, or non-yieldable boundary raises Lua error.
//   - debug.gethook() returns "external hook" for host hooks; debug.sethook and SetHostHook replace each other.
//   - HostHookFunc closures are reclaimed by Go GC when cleared or when the coroutine is collected.
//   - NewTemplate rejects leftover active host hooks.
func TestHostHookPUCComplianceAndLifecycle(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	// 1. Pure Lua debug.sethook MUST still forbid coroutine.yield (PUC-Rio spec).
	_, err := s.DoString(`
		local co = coroutine.create(function()
			debug.sethook(function() coroutine.yield() end, "l")
			local x = 1
			return x
		end)
		local ok, msg = coroutine.resume(co)
		assert(not ok, "pure Lua debug.sethook must not yield")
		assert(tostring(msg):find("attempt to yield", 1, true), tostring(msg))
	`)
	if err != nil {
		t.Fatalf("pure Lua debug.sethook yield check failed: %v", err)
	}

	// 2. debug.gethook() returns "external hook", mask, count; strict mask/count semantics; mutual replacement.
	countHits, lineHits := 0, 0
	var countLineHook moelua.HostHookFunc = func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
		switch ev {
		case moelua.HookCount:
			countHits++
		case moelua.HookLine:
			lineHits++
		}
		return nil
	}
	mustOK(t, s.SetHostHook(countLineHook, moelua.HookMaskCall|moelua.HookMaskLine, 5))
	if f, m, c, err := s.HostHook(); err != nil || f == nil || m != moelua.HookMaskCall|moelua.HookMaskLine || c != 5 {
		t.Fatalf("HostHook() = (%v, %v, %d, %v)", f != nil, m, c, err)
	}
	_, err = s.DoString(`
		local f, m, c = debug.gethook()
		assert(f == "external hook", "got " .. tostring(f))
		assert(m == "cl", "got " .. tostring(m))
		assert(c == 5, "got " .. tostring(c))
		local sum = 0; for i = 1, 10 do sum = sum + i end
		debug.sethook()
		local f2 = debug.gethook()
		assert(f2 == nil, "expected nil after debug.sethook()")
	`)
	if err != nil || countHits != 0 || lineHits == 0 {
		t.Fatalf("debug.gethook external hook check failed: err=%v countHits=%d lineHits=%d", err, countHits, lineHits)
	}
	// HookMaskCount with count <= 0 does not fire; mask == 0 disables hook while keeping base count.
	mustOK(t, s.SetHostHook(countLineHook, moelua.HookMaskCount, -3))
	_, err = s.DoString(`local sum = 0; for i = 1, 10 do sum = sum + i end`)
	mustOK(t, err)
	if _, m, c, err := s.HostHook(); err != nil || m != moelua.HookMaskCount || c != -3 || countHits != 0 {
		t.Fatalf("count=-3: mask=%v c=%d countHits=%d err=%v", m, c, countHits, err)
	}
	mustOK(t, s.SetHostHook(countLineHook, 0, 7))
	if f, m, c, err := s.HostHook(); err != nil || f != nil || m != 0 || c != 7 {
		t.Fatalf("mask=0,count=7: f=%v m=%v c=%d err=%v", f != nil, m, c, err)
	}

	// 3. ErrHookYield on main thread raises "attempt to yield from outside a coroutine".
	mustOK(t, s.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, _ int) error {
		return moelua.ErrHookYield
	}, moelua.HookMaskLine, 0))
	_, err = s.DoString(`local x = 1; return x`)
	mustOK(t, s.SetHostHook(nil, 0, 0))
	if err == nil || !strings.Contains(err.Error(), "outside a coroutine") {
		t.Fatalf("expected outside-coroutine error on main thread, got: %v", err)
	}

	// 4. ErrHookYield on call/return/tailcall hooks raises C-call boundary error (catchable by pcall).
	for _, tc := range []struct {
		name string
		mask moelua.HookMask
		src  string
	}{
		{"call", moelua.HookMaskCall, `local function helper(v) return v + 1 end; return function() return pcall(helper, 41) end`},
		{"return", moelua.HookMaskRet, `local function helper(v) return v + 1 end; return function() return pcall(helper, 41) end`},
		{"tailcall", moelua.HookMaskCall, `local function leaf(v) return v + 1 end; local function mid(v) return leaf(v) end; return function() return pcall(mid, 41) end`},
	} {
		fn, err := s.DoString(tc.src)
		if err != nil {
			t.Fatal(err)
		}
		co, err := s.NewThread(fn[0])
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, co.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
			if tc.name == "tailcall" {
				if ev == moelua.HookTailCall {
					return moelua.ErrHookYield
				}
				return nil
			}
			if ev == moelua.HookCall || ev == moelua.HookReturn || ev == moelua.HookTailCall {
				return moelua.ErrHookYield
			}
			return nil
		}, tc.mask, 0))
		r, yielded, err := co.Resume()
		if yielded {
			t.Fatalf("%s must not yield from call/return/tailcall hook", tc.name)
		}
		// Either outer coroutine errored on initial call hook, or inner pcall caught it.
		if err != nil {
			if !strings.Contains(err.Error(), "C-call boundary") {
				t.Fatalf("%s unexpected error: %v", tc.name, err)
			}
		} else if len(r) < 2 || r[0].IsTrue() || !strings.Contains(s.FormatValue(r[1]), "C-call boundary") {
			t.Fatalf("%s expected pcall to catch C-call boundary error, got %v", tc.name, r)
		}
	}

	// 5. ErrHookYield across non-yieldable Go callback boundary raises C-call boundary error.
	inInner := false
	if err := s.RegisterFunc("call_from_go", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		inInner = true
		defer func() { inInner = false }()
		return st.Call(args[0])
	}); err != nil {
		t.Fatal(err)
	}
	fnNonYield, err := s.DoString(`
		return function()
			return call_from_go(function()
				local a = 1
				return a + 1
			end)
		end
	`)
	if err != nil {
		t.Fatal(err)
	}
	coNY, err := s.NewThread(fnNonYield[0])
	if err != nil {
		t.Fatal(err)
	}
	mustOK(t, coNY.SetHostHook(func(_ *moelua.State, ev moelua.HookEvent, _ int) error {
		if ev == moelua.HookLine && inInner {
			return moelua.ErrHookYield
		}
		return nil
	}, moelua.HookMaskLine, 0))
	_, yielded, err := coNY.Resume()
	if yielded || err == nil || !strings.Contains(err.Error(), "C-call boundary") {
		t.Fatalf("expected C-call boundary error across Go call, got yielded=%v err=%v", yielded, err)
	}

	// 6. Go GC reclaims HostHookFunc closure payload after coroutine is Lua-GC-collected.
	type hookPayload struct{ data [64]byte }
	var wp weak.Pointer[hookPayload]
	func() {
		fnGC, err := s.DoString(`return function() return 1 end`)
		if err != nil {
			t.Fatal(err)
		}
		coGC, err := s.NewThread(fnGC[0])
		if err != nil {
			t.Fatal(err)
		}
		p := &hookPayload{}
		wp = weak.Make(p)
		mustOK(t, coGC.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, _ int) error {
			_ = p.data[0]
			return nil
		}, moelua.HookMaskLine, 0))
	}()
	s.CollectGarbage()
	reclaimed := false
	for range 20 {
		runtime.GC()
		if wp.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !reclaimed {
		t.Fatalf("HostHookFunc payload was not reclaimed after coroutine GC")
	}

	// 7. Replacing a host hook from inside a line hook does not double-fire the current line.
	var rehookLines []int
	var hookB moelua.HostHookFunc
	hookB = func(_ *moelua.State, ev moelua.HookEvent, line int) error {
		if ev == moelua.HookLine {
			rehookLines = append(rehookLines, line)
		}
		return nil
	}
	mustOK(t, s.SetHostHook(func(hs *moelua.State, ev moelua.HookEvent, line int) error {
		if ev == moelua.HookLine {
			rehookLines = append(rehookLines, line)
			return hs.SetHostHook(hookB, moelua.HookMaskLine, 0)
		}
		return nil
	}, moelua.HookMaskLine, 0))
	_, err = s.DoString("local a = 1 + 2 + 3\nlocal b = a * 2\nreturn b")
	mustOK(t, s.SetHostHook(nil, 0, 0))
	if err != nil {
		t.Fatalf("rehook inside line hook failed: %v", err)
	}
	if len(rehookLines) != 3 || rehookLines[0] != 1 || rehookLines[1] != 2 || rehookLines[2] != 3 {
		t.Fatalf("expected lines [1 2 3] after rehook, got %v", rehookLines)
	}

	// 8. NewTemplate must reject setup that leaves an active host hook (main thread or coroutine).
	if _, err := moelua.NewTemplate(func(ts *moelua.State) error {
		return ts.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, _ int) error { return nil }, moelua.HookMaskLine, 0)
	}); err == nil {
		t.Fatalf("expected NewTemplate to reject active host hook on main thread")
	}
	if _, err := moelua.NewTemplate(func(ts *moelua.State) error {
		f, derr := ts.DoString(`return function() return 1 end`)
		if derr != nil {
			return derr
		}
		c, cerr := ts.NewThread(f[0])
		if cerr != nil {
			return cerr
		}
		if err := c.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, _ int) error { return nil }, moelua.HookMaskLine, 0); err != nil {
			return err
		}
		return ts.SetGlobal("CO", c.Value())
	}); err == nil {
		t.Fatalf("expected NewTemplate to reject active host hook on coroutine")
	}

	// 9. State.SetHostHook and Thread.SetHostHook propagate OOM (preserving existing hook) and ErrStateClosed.
	ls := mustNewState(t, moelua.WithLibs(moelua.LibDebug))
	fn, err := ls.DoString(`HITS = 0; debug.sethook(function() HITS = HITS + 1 end, "", 1); return function() local a = 1; return a + 41 end`)
	mustOK(t, err)
	fnPin0, err := ls.Pin(fn[0])
	mustOK(t, err)
	defer fnPin0.Release()
	th, err := ls.NewThread(fn[0])
	mustOK(t, err)
	thPin0, err := ls.Pin(th.Value())
	mustOK(t, err)
	defer thPin0.Release()
	ls.CollectGarbage()
	ls.SetMemoryLimit(ls.MemoryUsage())
	noop := func(*moelua.State, moelua.HookEvent, int) error { return nil }
	if err := ls.SetHostHook(noop, moelua.HookMaskCount, 1); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("State.SetHostHook OOM = %v", err)
	}
	if err := th.SetHostHook(noop, moelua.HookMaskCount, 1); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("Thread.SetHostHook OOM = %v", err)
	}
	ls.SetMemoryLimit(0)
	mustOK(t, ls.SetGlobal("HITS", moelua.Int(0)))
	_, err = ls.Call1(fn[0])
	mustOK(t, err)
	if hits, err := ls.GetGlobal("HITS"); err != nil || hits.Int() == 0 {
		t.Fatalf("prior Lua hook lost: hits=%v err=%v", hits, err)
	}
	ls.Close()
	if !errors.Is(ls.SetHostHook(noop, moelua.HookMaskCount, 1), moelua.ErrStateClosed) ||
		!errors.Is(th.SetHostHook(noop, moelua.HookMaskCount, 1), moelua.ErrStateClosed) {
		t.Fatal("closed State/Thread SetHostHook did not return ErrStateClosed")
	}

	// 10. SetHostHook cleans direct & virtual registry._HOOKKEY and preserves old hook on __index error.
	_, err = s.DoString(`
		WK = setmetatable({}, {__mode = "v"})
		local f1 = function() end; WK[1] = f1; debug.sethook(f1, "l", -5)
	`)
	mustOK(t, err)
	if f, m, c, err := s.HostHook(); err != nil || f != nil || m != moelua.HookMaskLine || c != -5 {
		t.Fatalf("HostHook during Lua hook = (%v, %v, %d, %v)", f != nil, m, c, err)
	}
	mustOK(t, s.SetHostHook(noop, moelua.HookMaskCall, 0))
	mustOK(t, s.CollectGarbage())
	_, err = s.DoString(`
		assert(WK[1] == nil, "old Lua hook leaked on SetHostHook replace")
		local f2 = function() end; WK[2] = f2; debug.sethook(f2, "l")
		local r = debug.getregistry(); VH = r._HOOKKEY; r._HOOKKEY = nil
		setmetatable(r, {__index = {_HOOKKEY = VH}})
	`)
	mustOK(t, err)
	mustOK(t, s.SetHostHook(nil, 0, 0))
	mustOK(t, s.CollectGarbage())
	_, err = s.DoString(`
		assert(WK[2] == nil, "old Lua hook leaked through virtual _HOOKKEY")
		local r = debug.getregistry(); setmetatable(r, nil); r._HOOKKEY = VH; VH = nil
		debug.sethook(function() end, "l")
		r._HOOKKEY = nil
		setmetatable(r, {__index = function(_, k) if k == "_HOOKKEY" then error("idx-fail", 0) end end})
	`)
	mustOK(t, err)
	if err := s.SetHostHook(nil, 0, 0); err == nil || !strings.Contains(err.Error(), "idx-fail") {
		t.Fatalf("expected virtual _HOOKKEY __index error, got %v", err)
	}
	if _, m, _, err := s.HostHook(); err != nil || m != moelua.HookMaskLine {
		t.Fatalf("existing Lua hook lost after failed SetHostHook: mask=%v err=%v", m, err)
	}
	mustOK(t, s.Registry().SetMetatable(nil))
	mustOK(t, s.SetHostHook(nil, 0, 0))

	// 11. Coroutine host-hook inheritance across NewThread, create, and wrap with independent slots.
	var inhA, inhB int
	hA := func(_ *moelua.State, _ moelua.HookEvent, _ int) error { inhA++; return nil }
	hB := func(_ *moelua.State, _ moelua.HookEvent, _ int) error { inhB++; return nil }
	fnInh, err := s.DoString(`return function() local x = 1; x = x + 2; return x end`)
	mustOK(t, err)
	mustOK(t, s.SetHostHook(hA, moelua.HookMaskLine|moelua.HookMaskCount, 4))
	coNew, err := s.NewThread(fnInh[0])
	mustOK(t, err)
	_, err = s.DoString(`
		function _inh_fn() local x = 1; x = x + 2; return x end
		C1 = coroutine.create(_inh_fn)
		C2 = coroutine.create(_inh_fn)
		W1 = coroutine.wrap(_inh_fn)
	`)
	mustOK(t, err)
	c1Val, err := s.GetGlobal("C1")
	mustOK(t, err)
	c2Val, err := s.GetGlobal("C2")
	mustOK(t, err)
	c1, c2 := s.ThreadOf(c1Val), s.ThreadOf(c2Val)
	if f, m, c, err := c1.HostHook(); err != nil || f == nil || m != moelua.HookMaskLine|moelua.HookMaskCount || c != 4 {
		t.Fatalf("inherited C1 hook = (%v, %v, %d, %v)", f != nil, m, c, err)
	}
	mustOK(t, s.SetHostHook(nil, 0, 0))
	mustOK(t, c2.SetHostHook(hB, moelua.HookMaskCount, 2))
	inhA, inhB = 0, 0
	if r, y, err := coNew.Resume(); err != nil || y || len(r) != 1 || r[0].Int() != 3 || inhA == 0 {
		t.Fatalf("coNew resume: r=%v y=%v inhA=%d err=%v", r, y, inhA, err)
	}
	inhA = 0
	if r, y, err := c1.Resume(); err != nil || y || len(r) != 1 || r[0].Int() != 3 || inhA == 0 {
		t.Fatalf("C1 resume: r=%v y=%v inhA=%d err=%v", r, y, inhA, err)
	}
	inhA = 0
	if r, err := s.DoString(`return W1()`); err != nil || len(r) != 1 || r[0].Int() != 3 || inhA == 0 {
		t.Fatalf("W1 call: r=%v inhA=%d err=%v", r, inhA, err)
	}
	if _, _, err := c2.Resume(); err != nil || inhB == 0 {
		t.Fatalf("C2 replacement hook failed: inhB=%d err=%v", inhB, err)
	}

	// 12. Mixed count+line host hook yield order, error override, and close-in-hook safety.
	runMix := func(count int, yieldInCount bool) []string {
		fn, derr := s.DoString(`return load("local a = 1\nlocal b = a + 2\nlocal c = b + 3\nreturn c\n")`)
		mustOK(t, derr)
		co, cerr := s.NewThread(fn[0])
		mustOK(t, cerr)
		var evs []string
		mustOK(t, co.SetHostHook(func(hs *moelua.State, ev moelua.HookEvent, _ int) error {
			info, ok, ierr := hs.GetStackInfo(0, "l")
			mustOK(t, ierr)
			if !ok {
				t.Fatal("missing frame 0 in hook")
			}
			evs = append(evs, ev.String()+":"+string(rune('0'+info.CurrentLine)))
			if (yieldInCount && ev == moelua.HookCount) || (!yieldInCount && ev == moelua.HookLine) {
				return moelua.ErrHookYield
			}
			return nil
		}, moelua.HookMaskCount|moelua.HookMaskLine, count))
		for range 12 {
			r, y, rerr := co.Resume()
			mustOK(t, rerr)
			if !y {
				if len(r) != 1 || r[0].Int() != 6 {
					t.Fatalf("unexpected mix result: %v", r)
				}
				break
			}
			evs = append(evs, "Y")
		}
		return evs
	}
	if got := strings.Join(runMix(1, true), ","); got != "count:1,line:1,Y,count:2,line:2,Y,count:3,line:3,Y,count:4,line:4,Y" {
		t.Fatalf("mixed count=1 yield-in-count = %s", got)
	}
	if got := strings.Join(runMix(3, false), ","); got != "line:1,Y,count:2,line:2,Y,line:3,Y,count:4,line:4,Y" {
		t.Fatalf("mixed count=3 yield-in-line = %s", got)
	}
	{
		fn, derr := s.DoString(`return load("local a = 1\nlocal b = a + 2\nreturn b\n")`)
		mustOK(t, derr)
		co, cerr := s.NewThread(fn[0])
		mustOK(t, cerr)
		mustOK(t, co.SetHostHook(func(hs *moelua.State, ev moelua.HookEvent, line int) error {
			if ev == moelua.HookCount {
				return moelua.ErrHookYield
			}
			if line == 3 {
				return hs.Errorf("line-overrides-count-yield")
			}
			return nil
		}, moelua.HookMaskCount|moelua.HookMaskLine, 1))
		sawErr := false
		for range 5 {
			_, y, rerr := co.Resume()
			if rerr != nil {
				if y || !strings.Contains(rerr.Error(), "line-overrides-count-yield") {
					t.Fatalf("unexpected line-override result: y=%v err=%v", y, rerr)
				}
				if info, ok, ierr := co.GetStackInfo(0, "l"); ierr != nil || !ok || info.CurrentLine != 3 {
					t.Fatalf("post-error line = (%+v, %v, %v), want line 3", info, ok, ierr)
				}
				sawErr = true
				break
			}
			if !y {
				t.Fatal("expected line error")
			}
		}
		if !sawErr {
			t.Fatal("expected line error before exhausting resumes")
		}
	}
	for _, mask := range []moelua.HookMask{moelua.HookMaskCall, moelua.HookMaskRet, moelua.HookMaskLine, moelua.HookMaskCount, moelua.HookMaskLine | moelua.HookMaskCount} {
		cs := mustNewState(t)
		mustOK(t, cs.SetHostHook(func(st *moelua.State, _ moelua.HookEvent, _ int) error {
			st.Close()
			return nil
		}, mask, 1))
		if _, err := cs.DoString("return 1"); !errors.Is(err, moelua.ErrStateClosed) {
			t.Fatalf("close-in-hook mask=%v got err=%v, want ErrStateClosed", mask, err)
		}
	}

	// 13. Host debug reflection APIs, cross-State check, and closed-State error propagation.
	fRes, err := s.DoString(`
		local x, y = 10, 20
		local function f1(a, b, ...) local c = a + b + x; return c, ... end
		local function f2() return y end
		return f1, f2, load(string.dump(f1, true))
	`)
	mustOK(t, err)
	f1, f2, stripped := fRes[0], fRes[1], fRes[2]
	fi, err := s.GetFuncInfo(f1, "nSlutrfL")
	mustOK(t, err)
	if fi.What != "Lua" || fi.NParams != 2 || !fi.IsVararg || fi.NUps != 1 || len(fi.ActiveLines) == 0 {
		t.Fatalf("unexpected f1 GetFuncInfo: %+v", fi)
	}
	if si, err := s.GetFuncInfo(stripped, "SL"); err != nil || si.Source != "=?" || si.ActiveLines == nil || len(si.ActiveLines) != 0 {
		t.Fatalf("unexpected stripped GetFuncInfo: %+v err=%v", si, err)
	}
	if _, err := s.GetFuncInfo(f1, ">S"); err == nil {
		t.Fatal("expected error for leading '>'")
	}
	if _, err := s.GetFuncInfo(moelua.Int(1), "S"); err == nil {
		t.Fatal("expected error for non-function")
	}
	if p1, ok, err := s.GetFuncParam(f1, 1); err != nil || !ok || p1 != "a" {
		t.Fatalf("GetFuncParam(f1, 1) = (%q, %v, %v)", p1, ok, err)
	}
	id1, ok1, err := s.UpvalueID(f1, 1)
	mustOK(t, err)
	id2, ok2, err := s.UpvalueID(f2, 1)
	mustOK(t, err)
	if !ok1 || !ok2 || id1 == id2 {
		t.Fatalf("UpvalueID mismatch: (%d,%v) vs (%d,%v)", id1, ok1, id2, ok2)
	}
	mustOK(t, s.UpvalueJoin(f2, 1, f1, 1))
	if id2After, _, err := s.UpvalueID(f2, 1); err != nil || id2After != id1 {
		t.Fatalf("UpvalueJoin did not unify IDs: %d vs %d err=%v", id2After, id1, err)
	}
	if name, ok, err := s.SetFuncUpvalue(f2, 1, moelua.Int(99)); err != nil || !ok || name != "y" {
		t.Fatalf("SetFuncUpvalue = (%q, %v, %v)", name, ok, err)
	}
	if _, val, ok, err := s.GetFuncUpvalue(f1, 1); err != nil || !ok || val.Int() != 99 {
		t.Fatalf("shared upvalue not updated: (%v, %v, %v)", val, ok, err)
	}
	gfn, err := s.NewFunc1("gfn", func(st *moelua.State, _ []moelua.Value) (moelua.Value, error) {
		v, _ := st.Upvalue(1)
		return v, nil
	}, moelua.Int(7))
	mustOK(t, err)
	if _, ok, err := s.SetFuncUpvalue(gfn, 1, moelua.Int(42)); err != nil || !ok {
		t.Fatalf("SetFuncUpvalue on Go closure = (%v, %v)", ok, err)
	}
	if r, err := s.Call1(gfn); err != nil || r.Int() != 42 {
		t.Fatalf("Go closure after SetFuncUpvalue = (%v, %v)", r, err)
	}
	if _, ok, err := s.UpvalueID(gfn, 1); err != nil || !ok {
		t.Fatalf("Go closure UpvalueID = (%v, %v)", ok, err)
	}
	cfn, err := s.DoString(`return function(a, ...) local b = a + 1; coroutine.yield(); return a, b, ... end`)
	mustOK(t, err)
	co, err := s.NewThread(cfn[0])
	mustOK(t, err)
	_, y, err := co.Resume(moelua.Int(10), moelua.Int(20), moelua.Int(30))
	mustOK(t, err)
	depth, err := co.StackDepth()
	mustOK(t, err)
	has1, err := co.HasStack(1)
	mustOK(t, err)
	has2, err := co.HasStack(2)
	mustOK(t, err)
	if !y || depth != 2 || !has1 || has2 {
		t.Fatalf("co stack depth=%d has1=%v has2=%v", depth, has1, has2)
	}
	if n, v, ok, err := co.GetLocal(1, -1); err != nil || !ok || n != "(vararg)" || v.Int() != 20 {
		t.Fatalf("co vararg -1 = (%q, %v, %v, %v)", n, v, ok, err)
	}
	if _, ok, err := co.SetLocal(1, 1, moelua.Int(100)); err != nil || !ok {
		t.Fatalf("co SetLocal(1, 1) = (%v, %v)", ok, err)
	}
	if _, ok, err := co.SetLocal(1, -1, moelua.Int(200)); err != nil || !ok {
		t.Fatalf("co SetLocal(1, -1) = (%v, %v)", ok, err)
	}
	if tb, err := co.Traceback("hdr", 0); err != nil || !strings.HasPrefix(tb, "hdr\nstack traceback:") {
		t.Fatalf("unexpected co.Traceback: (%q, %v)", tb, err)
	}
	finalRes, y, err := co.Resume()
	mustOK(t, err)
	if y || len(finalRes) != 4 || finalRes[0].Int() != 100 || finalRes[1].Int() != 11 || finalRes[2].Int() != 200 || finalRes[3].Int() != 30 {
		t.Fatalf("unexpected resumed locals/varargs: %v", finalRes)
	}
	// Representative miss-vs-closed error propagation and cross-State thread rejection.
	if _, _, ok, err := co.GetLocal(100, 1); err != nil || ok {
		t.Fatalf("open miss co.GetLocal = (%v, %v)", ok, err)
	}
	if _, _, ok, err := s.GetFuncUpvalue(f1, 99); err != nil || ok {
		t.Fatalf("open miss GetFuncUpvalue = (%v, %v)", ok, err)
	}
	s2 := mustNewState(t)
	defer s2.Close()
	if _, _, _, err := moelua.GetLocalCrossStateForTest(s2, co, 0, 1); err == nil {
		t.Fatal("expected cross-State vm.State.GetLocal error")
	}
	s.Close()
	if _, _, _, err := s.HostHook(); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("closed State.HostHook = %v", err)
	}
	if _, _, _, err := co.GetLocal(100, 1); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("closed Thread.GetLocal = %v", err)
	}
	if _, err := co.Traceback("", 0); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("closed Thread.Traceback = %v", err)
	}
	if _, _, _, err := s.GetFuncUpvalue(f1, 99); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("closed GetFuncUpvalue = %v", err)
	}
	if err := s.UpvalueJoin(f1, 1, f2, 1); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("closed UpvalueJoin = %v", err)
	}
}

// TestHostHookZeroAllocPerInvocation confirms firing a Go host hook on line/count events
// allocates zero Go heap objects per invocation.
func TestHostHookZeroAllocPerInvocation(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	fn, err := s.DoString(`
		SUM = 0
		return function()
			local sum = 0
			for i = 1, 200 do
				sum = sum + i
			end
			SUM = sum
		end
	`)
	if err != nil {
		t.Fatal(err)
	}
	fnPin, err := s.Pin(fn[0])
	if err != nil {
		t.Fatal(err)
	}
	defer fnPin.Release()

	var hits int
	mustOK(t, s.SetHostHook(func(_ *moelua.State, _ moelua.HookEvent, _ int) error {
		hits++
		return nil
	}, moelua.HookMaskLine|moelua.HookMaskCount, 10))
	defer func() { _ = s.SetHostHook(nil, 0, 0) }()

	// Warm up once.
	if _, err := s.Call1(fnPin.Value()); err != nil {
		t.Fatal(err)
	}
	sum, err := s.GetGlobal("SUM")
	if err != nil {
		t.Fatal(err)
	}
	if hits < 100 || sum.Int() != 20100 {
		t.Fatalf("expected host hook hits >= 100 and SUM=20100, got hits=%d SUM=%v", hits, sum)
	}

	allocs := testing.AllocsPerRun(50, func() {
		if _, err := s.Call1(fnPin.Value()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 Go allocs/run across %d host hook invocations, got %.2f", hits, allocs)
	}
}
