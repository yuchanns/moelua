package moelua_test

import (
	"errors"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func contIdent(_ *moelua.State, r []moelua.Value) ([]moelua.Value, error) { return r, nil }

func contPKDone(_ *moelua.State, r []moelua.Value, err error) ([]moelua.Value, error) {
	if err != nil {
		var le *moelua.LuaError
		if !errors.As(err, &le) {
			return nil, err
		}
		return []moelua.Value{moelua.Bool(false), le.Value()}, nil
	}
	return append([]moelua.Value{moelua.Bool(true)}, r...), nil
}

func registerContHelper(t *testing.T, s *moelua.State, names ...string) {
	t.Helper()
	for _, name := range names {
		switch name {
		case "go_yk":
			mustOK(t, s.RegisterFunc(name, func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				return nil, st.YieldK(contIdent, args...)
			}))
		case "go_ck":
			mustOK(t, s.RegisterFunc(name, func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				return nil, st.CallK(args[0], contIdent, args[1:]...)
			}))
		case "go_ck_nil":
			mustOK(t, s.RegisterFunc(name, func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				return nil, st.CallK(args[0], nil, args[1:]...)
			}))
		case "go_pk":
			mustOK(t, s.RegisterFunc(name, func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				return nil, st.CallProtectedK(args[0], moelua.Nil(), contPKDone, args[1:]...)
			}))
		default:
			t.Fatalf("unknown helper %q", name)
		}
	}
}

func TestCoroutineThreadIdentityAndYieldability(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()
	mainTh := s.MainThread()
	cur, isMain := s.CurrentThread()
	if mainTh == nil || !mainTh.IsMain() || mainTh.IsYieldable() || s.IsYieldable() || cur == nil || !isMain || cur.Value() != mainTh.Value() {
		t.Fatalf("main thread identity/yieldability mismatch")
	}
	mustOK(t, s.RegisterFunc("probe", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		c, m := st.CurrentThread()
		return []moelua.Value{c.Value(), moelua.Bool(m), moelua.Bool(c.IsMain()), moelua.Bool(st.IsYieldable()), moelua.Bool(c.IsYieldable())}, nil
	}))
	mustOK(t, s.RegisterFunc("sync_call", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) { return st.Call(args[0]) }))
	registerContHelper(t, s, "go_ck_nil", "go_pk")

	_, err := s.DoString(`
		local main, isMain = coroutine.running()
		local p_th, p_m, p_im, p_sy, p_ty = probe()
		assert(isMain and p_th == main and p_m and p_im and not p_sy and not p_ty)
		local co
		co = coroutine.create(function()
			local c, m, im, sy, ty = probe()
			assert(c == co and not m and not im and sy and ty)
			local _, _, _, sy2, ty2 = sync_call(probe)
			local _, _, _, sy3, ty3 = go_ck_nil(probe)
			local _, _, _, _, sy4, ty4 = go_pk(probe)
			assert(not sy2 and not ty2 and sy3 and ty3 and sy4 and ty4)
			local inner = coroutine.create(function()
				local ic, im2, _, isy, ity = probe()
				assert(ic ~= co and not im2 and isy and ity and coroutine.isyieldable(co) and not coroutine.isyieldable(main))
				return "inner-ok"
			end)
			assert(select(2, coroutine.resume(inner)) == "inner-ok")
			return "co-ok"
		end)
		assert(select(2, coroutine.resume(co)) == "co-ok")
	`)
	mustOK(t, err)
}

func TestCoroutineYieldContinuationsAndHooks(t *testing.T) {
	runCore := func(t *testing.T, opts ...moelua.Option) {
		t.Helper()
		s := mustNewState(t, opts...)
		defer s.Close()
		kCalledOnErr := false
		registerContHelper(t, s, "go_ck_nil")
		mustOK(t, s.RegisterFunc("go_yield", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) { return nil, st.Yield(args...) }))
		mustOK(t, s.RegisterFunc1("go_yield1", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
			return moelua.Nil(), st.Yield(args...)
		}))
		mustOK(t, s.RegisterFunc("go_ck_tag", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			tag := st.FormatValue(args[1])
			return nil, st.CallK(args[0], func(st2 *moelua.State, res []moelua.Value) ([]moelua.Value, error) {
				if tag == "skip" {
					kCalledOnErr = true
				}
				tv, err := st2.NewString(tag)
				if err != nil {
					return nil, err
				}
				return append([]moelua.Value{tv}, res...), nil
			}, args[2:]...)
		}))
		upvFn, err := s.NewFunc("go_yieldk_upv", func(st *moelua.State, args []moelua.Value) (res []moelua.Value, retErr error) {
			sc := st.OpenCloseScope()
			defer func() { retErr = sc.Close(retErr) }()
			if _, err := sc.ToClose(args[0]); err != nil {
				return nil, err
			}
			cur, _ := st.Upvalue(1)
			step1 := cur.Int() + 10
			st.SetUpvalue(1, moelua.Int(step1))
			return nil, st.YieldK(func(st2 *moelua.State, r1 []moelua.Value) ([]moelua.Value, error) {
				u1, _ := st2.Upvalue(1)
				v1 := u1.Int() + r1[0].Int()
				st2.SetUpvalue(1, moelua.Int(v1))
				return nil, st2.YieldK(func(st3 *moelua.State, r2 []moelua.Value) ([]moelua.Value, error) {
					u2, _ := st3.Upvalue(1)
					return []moelua.Value{moelua.Int(u2.Int() + r2[0].Int()), r2[1]}, nil
				}, moelua.Int(v1))
			}, moelua.Int(step1))
		}, moelua.Int(5))
		mustOK(t, err)
		mustOK(t, s.SetGlobal("go_yieldk_upv", upvFn))

		mustOK(t, s.RegisterFunc("go_pcallk_ext", func(st *moelua.State, args []moelua.Value) (res []moelua.Value, retErr error) {
			sc := st.OpenCloseScope()
			defer func() { retErr = sc.Close(retErr) }()
			if !args[0].IsNil() {
				if _, err := sc.ToClose(args[0]); err != nil {
					return nil, err
				}
			}
			raiseInK := len(args) > 3 && args[3].IsTrue()
			return nil, st.CallProtectedK(args[1], args[2], func(st2 *moelua.State, r []moelua.Value, err error) ([]moelua.Value, error) {
				if raiseInK {
					return nil, errors.New("k-boom")
				}
				if err != nil {
					st2.CollectGarbage()
					var le *moelua.LuaError
					if !errors.As(err, &le) {
						return nil, errors.New("expected *LuaError")
					}
					ks, serr := st2.NewString(le.Kind().String())
					if serr != nil {
						return nil, serr
					}
					return []moelua.Value{moelua.Bool(false), le.Value(), ks}, nil
				}
				return append([]moelua.Value{moelua.Bool(true)}, r...), nil
			})
		}))

		_, err = s.DoString(`
			local ok0, err0 = pcall(go_yield, 1)
			assert(not ok0 and err0:find("attempt to yield from outside a coroutine", 1, true))
			local co1 = coroutine.create(function()
				local a, b = go_yield(10, 20)
				local c, d = go_yield(), go_yield1("f1")
				local mt = { __add = function(x, y) return go_yield(x.v + y.v) end }
				local m = setmetatable({v=3}, mt) + setmetatable({v=4}, mt)
				local function tc() return go_yield(a + b, c, d, m) end
				return tc()
			end)
			assert(select(2, coroutine.resume(co1)) == 10 and select(2, coroutine.resume(co1, 100, 200)) == nil)
			assert(select(2, coroutine.resume(co1, "z")) == "f1" and select(2, coroutine.resume(co1, "g")) == 7)
			local r5, s1, s2, s3, s4 = coroutine.resume(co1, 70)
			assert(r5 and s1 == 300 and s2 == "z" and s3 == "g" and s4 == 70 and select(2, coroutine.resume(co1, "done")) == "done")

			local klog = {}
			local ktbc = setmetatable({}, { __close = function(_, e) klog[#klog+1] = "kc:" .. tostring(e); coroutine.yield("kc") end })
			local co_k = coroutine.create(function() return go_yieldk_upv(ktbc) end)
			assert(select(2, coroutine.resume(co_k)) == 15 and #klog == 0 and select(2, coroutine.resume(co_k, 4)) == 19 and #klog == 0)
			assert(select(2, coroutine.resume(co_k, 6, "tag")) == "kc")
			local ko4, ka, kb = coroutine.resume(co_k)
			assert(ko4 and ka == 25 and kb == "tag" and klog[1] == "kc:nil")

			local callable = setmetatable({}, { __call = function(_, a, b) local y = coroutine.yield(a + b); return y, y * 2 end })
			local co_ck = coroutine.create(function()
				local function tc(x) return go_ck_tag(function(y) return go_ck_nil(callable, y, 5) end, "L2", x + 1) end
				return go_ck_tag(tc, "L1", 10)
			end)
			assert(select(2, coroutine.resume(co_ck)) == 16)
			local ock, a, b, c, d = coroutine.resume(co_ck, 7)
			assert(ock and a == "L1" and b == "L2" and c == 7 and d == 14)
			local eok, eerr = pcall(go_ck_tag, function() error("callk-err") end, "skip")
			assert(not eok and eerr:find("callk-err", 1, true))

			local plog = {}
			local co2 = coroutine.create(function()
				return go_pcallk_ext(setmetatable({}, { __close = function(_, e) plog[#plog+1] = "outer:" .. tostring(e) end }),
					function()
						local _ <close> = setmetatable({}, { __close = function(_, e) plog[#plog+1] = "inner:" .. tostring(e); coroutine.yield("icy") end })
						coroutine.yield("body"); error("boom", 0)
					end, nil, false)
			end)
			assert(select(2, coroutine.resume(co2)) == "body" and select(2, coroutine.resume(co2)) == "icy")
			local c2ok, p_ok, p_ev, p_kind = coroutine.resume(co2)
			assert(c2ok and p_ok == false and p_ev == "boom" and p_kind == "runtime" and table.concat(plog, "|") == "inner:boom|outer:nil")

			local seen_in, seen_out = 0, 0
			local ok3, r3 = xpcall(function()
				return go_pcallk_ext(nil, function() error("inner", 0) end, function(e) seen_in = seen_in + 1; return e end, true)
			end, function(e) seen_out = seen_out + 1; return "out:" .. tostring(e) end)
			assert(not ok3 and seen_in == 1 and seen_out == 1 and r3:find("k-boom", 1, true))
			local pokt, pevt = go_pcallk_ext(nil, function() error({ tag = "alive" }) end, nil, false)
			assert(pokt == false and type(pevt) == "table" and pevt.tag == "alive")
			local rec; rec = function(e) error(e) end
			local pokh, pevh, pkh = go_pcallk_ext(nil, function() error("x") end, rec, false)
			assert(pokh == false and pevh == "error in error handling" and pkh == "handler")
		`)
		mustOK(t, err)
		if kCalledOnErr {
			t.Fatal("CallK continuation must not run when child call errors")
		}
	}
	t.Run("interp", func(t *testing.T) { runCore(t) })
	t.Run("JIT", func(t *testing.T) { runCore(t, moelua.WithJIT()) })

	// Handlers, debug.getlocal/setlocal/getinfo, return hook transfer ranges, GoFunc1 CallK, and host hooks.
	s := mustNewState(t)
	defer s.Close()
	registerContHelper(t, s, "go_yk", "go_ck", "go_pk")
	mustOK(t, s.RegisterFunc("go_xp", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, st.CallProtectedK(args[1], args[0], contPKDone, args[2:]...)
	}))
	for _, nm := range []string{"go_tbc", "go_tby"} {
		mustOK(t, s.RegisterFunc(nm, func(st *moelua.State, args []moelua.Value) (res []moelua.Value, retErr error) {
			sc := st.OpenCloseScope()
			defer func() { retErr = sc.Close(retErr) }()
			if _, err := sc.ToClose(args[0]); err != nil {
				return nil, err
			}
			if nm == "go_tbc" {
				return nil, st.YieldK(contIdent, args[1:]...)
			}
			return nil, st.Yield(args[1:]...)
		}))
	}
	for _, nm := range []string{"h_A", "h_B", "h_sync"} {
		mustOK(t, s.RegisterFunc(nm, func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			h := func(stH *moelua.State, v moelua.Value) (moelua.Value, error) {
				return stH.NewString(nm + ":" + stH.FormatValue(v))
			}
			if nm == "h_sync" {
				r, err := st.CallProtectedWithHandler(args[0], h, args[1:]...)
				return contPKDone(st, r, err)
			}
			return nil, st.CallProtectedKWithHandler(args[0], h, contPKDone, args[1:]...)
		}))
	}
	causeSentinel := errors.New("cause-sentinel")
	mustOK(t, s.RegisterFunc("fail_cause", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, causeSentinel
	}))
	mustOK(t, s.RegisterFunc("pk_cause", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, st.CallProtectedK(args[0], moelua.Nil(), func(_ *moelua.State, _ []moelua.Value, err error) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Bool(errors.Is(err, causeSentinel))}, nil
		}, args[1:]...)
	}))
	mustOK(t, s.RegisterFunc("pk_inspect_k", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, st.CallProtectedK(args[0], moelua.Nil(), func(st2 *moelua.State, r []moelua.Value, err error) ([]moelua.Value, error) {
			fn, gerr := st2.GetGlobal("inspect_k")
			if gerr != nil {
				return nil, gerr
			}
			if _, cerr := st2.Call(fn); cerr != nil {
				return nil, cerr
			}
			if err != nil {
				le := err.(*moelua.LuaError)
				if le.Kind() != moelua.ErrorRuntime {
					return nil, errors.New("unexpected error kind")
				}
				return []moelua.Value{le.Value()}, nil
			}
			return r, nil
		})
	}))
	mustOK(t, s.RegisterFunc("k_checkstr", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		sc := st.OpenCloseScope()
		if _, err := sc.ToClose(args[0]); err != nil {
			return nil, err
		}
		// Appending to borrowed args right after ToClose must reallocate, never clobbering args[0]'s TBC slot.
		if ext := append(args, moelua.Int(99)); len(ext) != len(args)+1 {
			return nil, errors.New("unexpected append length")
		}
		resB := args[2]
		return nil, st.CallK(args[1], func(st2 *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
			// Registering a TBC slot right after borrowed r and appending to r tests continuation slice cap.
			if _, err := sc.ToClose(resB); err != nil {
				return nil, err
			}
			if ext := append(r, moelua.Int(99)); len(ext) != len(r)+1 {
				return nil, errors.New("unexpected append length")
			}
			if err := st2.CheckStack(512, "k"); err != nil {
				return nil, err
			}
			if _, err := st2.CheckString(r, 1); err != nil {
				return nil, err
			}
			return append(r, moelua.Int(43)), sc.Close(nil)
		})
	}))

	_, err := s.DoString(`
		local ca = coroutine.create(function() return h_A(function() coroutine.yield("ya"); error("ea", 0) end) end)
		local cb = coroutine.create(function() return h_B(function() coroutine.yield("yb"); error("eb", 0) end) end)
		assert(select(2, coroutine.resume(ca)) == "ya" and select(2, coroutine.resume(cb)) == "yb")
		local _, bok, bev = coroutine.resume(cb)
		local _, aok, aev = coroutine.resume(ca)
		assert(bok == false and bev == "h_B:eb" and aok == false and aev == "h_A:ea")

		local fail = function() error("err", 0) end
		for _, mode in ipairs{"getinfo", "getlocal"} do
			local count = 0
			local f = function() count = 2; error("err", 0) end
			debug.sethook(function()
				if mode == "getinfo" then debug.getinfo(2, "f")
				elseif count > 0 then count = count - 1; if count == 0 then debug.getlocal(5, 1) end end
			end, "c")
			assert(select(2, h_sync(f)) == "h_sync:err" and select(2, h_A(f)) == "h_A:err")
			assert(select(3, h_A(h_B, f)) == "h_B:err" and select(3, h_sync(h_B, f)) == "h_B:err" and select(3, h_B(h_sync, f)) == "h_sync:err")
			assert(select(2, h_A(function() assert(select(2, h_B(fail)) == "h_B:err"); error("outer", 0) end)) == "h_A:outer")
			debug.sethook()
		end

		local h1, h2 = function(e) return "A:" .. e end, function(e) return "B:" .. e end
		local okx, ex = go_xp(h1, function()
			local n, v = debug.getlocal(2, 1)
			assert(n == "(C temporary)" and v == h1 and debug.setlocal(2, 1, h2) == "(C temporary)")
			error("err", 0)
		end)
		assert(okx == false and ex == "B:err")
		local cox = coroutine.create(go_xp)
		assert(select(2, coroutine.resume(cox, h1, function() coroutine.yield(7); error("err", 0) end)) == 7)
		local nx, vx = debug.getlocal(cox, 2, 1)
		assert(nx == "(C temporary)" and vx == h1 and debug.setlocal(cox, 2, 1, h2) == "(C temporary)")
		local rx, rox, rex = coroutine.resume(cox)
		assert(rx and rox == false and rex == "B:err")
		local pokm, pvm = go_pk(function() assert(debug.setlocal(2, 1, false) == nil); return 42 end)
		assert(pokm == true and pvm == 42)

		function inspect_k()
			local n1, v1 = debug.getlocal(2, 1)
			local n2, v2 = debug.getlocal(2, 2)
			assert(n1 == "(C temporary)" and v1 == 42 and n2 == "(C temporary)" and v2 == 43 and debug.getlocal(2, 3) == nil)
			assert(debug.setlocal(2, 1, 99) == "(C temporary)")
		end
		local a1, b1 = pk_inspect_k(function() return 42, 43 end)
		assert(a1 == 99 and b1 == 43)
		local coi = coroutine.create(pk_inspect_k)
		assert(select(2, coroutine.resume(coi, function() return coroutine.yield(1) end)) == 1)
		local oi, a2, b2 = coroutine.resume(coi, 42, 43)
		assert(oi and a2 == 99 and b2 == 43)

		-- Stack growth + debug.setlocal mirroring (borrowed r sees live 99, old table collected)
		-- and CallProtectedK error snapshot rooting across debug.setlocal + full GC.
		local function grow80(n) if n > 0 then return 1 + grow80(n - 1) end return 0 end
		local weakOld = setmetatable({}, { __mode = "v" })
		function inspect_k()
			grow80(80)
			local n1, v1 = debug.getlocal(2, 1)
			assert(n1 == "(C temporary)" and type(v1) == "table" and v1.tag == 42)
			weakOld[1] = v1
			assert(debug.setlocal(2, 1, 99) == "(C temporary)")
			v1 = nil
			collectgarbage("collect"); collectgarbage("collect")
			local _, cur = debug.getlocal(2, 1)
			assert(cur == 99)
		end
		local cor = coroutine.create(pk_inspect_k)
		assert(select(2, coroutine.resume(cor, function() coroutine.yield(1); return { tag = 42 }, 43 end)) == 1)
		local or1, ra, rb = coroutine.resume(cor)
		assert(or1 and ra == 99 and rb == 43 and weakOld[1] == nil)
		local coe = coroutine.create(pk_inspect_k)
		assert(select(2, coroutine.resume(coe, function() coroutine.yield(1); error({ tag = 42 }, 0) end)) == 1)
		local oe1, ev = coroutine.resume(coe)
		assert(oe1 and type(ev) == "table" and ev.tag == 42 and weakOld[1] == ev)

		-- CheckString coercion inside k with preceding TBC + CheckStack(512) + capped append(args/r).
		local cclosed = 0
		local cres = setmetatable({}, { __close = function() cclosed = cclosed + 1 end })
		local sv, ext = k_checkstr(cres, function() return 42 end, cres)
		assert(type(sv) == "string" and sv == "42" and ext == 43 and cclosed == 2)

		-- framePCall local visibility, __close mutating error slot (sync & yield), and GC of replaced error table.
		local weakErr = setmetatable({}, { __mode = "v" })
		local function clMut(x, e)
			local n, v = debug.getlocal(2, x.pos)
			assert(n == "(C temporary)" and v == e)
			weakErr[1] = e
			assert(debug.setlocal(2, x.pos, "replaced") == "(C temporary)")
			e, v = nil, nil
			collectgarbage("collect"); collectgarbage("collect")
			assert(weakErr[1] == nil)
			if coroutine.isyieldable() then coroutine.yield("paused") end
		end
		local function failClose(pos)
			local _ <close> = setmetatable({ pos = pos }, { __close = clMut })
			error({}, 0)
		end
		local pko1, pkv1 = go_pk(failClose, 4)
		local xpo1, xpv1 = go_xp(function(e) return e end, failClose, 5)
		assert(pko1 == false and pkv1 == "replaced" and xpo1 == false and xpv1 == "replaced")
		local coc = coroutine.create(function()
			local a, b = go_pk(failClose, 4)
			local c, d = go_xp(function(e) return e end, failClose, 5)
			return a, b, c, d
		end)
		for range_i = 1, 2 do
			assert(select(2, coroutine.resume(coc)) == "paused")
			collectgarbage("collect"); collectgarbage("collect")
			assert(weakErr[1] == nil)
		end
		local ocr, a, b, c, d = coroutine.resume(coc)
		assert(ocr and a == false and b == "replaced" and c == false and d == "replaced")
		local function testCause(slotIdx, replace)
			local _ <close> = setmetatable({}, { __close = function(_, e)
				if coroutine.isyieldable() then coroutine.yield("c") end
				local _, cur = debug.getlocal(2, slotIdx)
				if slotIdx == 5 then assert(cur == e) end
				assert(debug.setlocal(2, slotIdx, replace and "replaced" or cur) == "(C temporary)")
			end })
			fail_cause()
		end
		assert(pk_cause(testCause, 1, false) == true and pk_cause(testCause, 5, false) == true and pk_cause(testCause, 5, true) == false)
		local cocs = coroutine.create(function()
			return pk_cause(testCause, 1, false), pk_cause(testCause, 5, false), pk_cause(testCause, 5, true)
		end)
		for _ = 1, 3 do assert(select(2, coroutine.resume(cocs)) == "c") end
		local okcs, cs1, cs2, cs3 = coroutine.resume(cocs)
		assert(okcs and cs1 == true and cs2 == true and cs3 == false)

		local function check_ret(fn, setIdx, ...)
			local seen
			local c = coroutine.create(fn)
			debug.sethook(c, function()
				local info = debug.getinfo(2, "rf")
				if info.func == fn then seen = info.ftransfer .. ":" .. info.ntransfer; debug.setlocal(2, setIdx, 99) end
			end, "r")
			local r = table.pack(coroutine.resume(c, ...))
			if coroutine.status(c) == "suspended" then r = table.pack(coroutine.resume(c, 11, 12)) end
			return seen, r
		end
		local syk, ryk = check_ret(go_yk, 1, 1, 2)
		assert(syk == "1:2" and ryk[2] == 99 and ryk[3] == 12)
		local sck, rck = check_ret(go_ck, 1, function() return 11, 12 end)
		assert(sck == "1:2" and rck[2] == 99 and rck[3] == 12)
		local spk, rpk = check_ret(go_pk, 1, function() return 11, 12 end)
		assert(spk == "1:3" and rpk[2] == 99 and rpk[3] == 11 and rpk[4] == 12)
		for _, fn in ipairs{go_tbc, go_tby} do
			local closed = 0
			local st, rt = check_ret(fn, 2, setmetatable({}, { __close = function() closed = closed + 1 end }), 1, 2)
			assert(st == "2:2" and closed == 1 and rt[2] == 99 and rt[3] == 12)
		end
	`)
	mustOK(t, err)

	// Direct Go Call1 -> GoFunc1 CallK, host hook sequence (no extra pcall frame), and host hook Yield().
	mustOK(t, s.RegisterFunc1("ck_fast", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		return moelua.Nil(), st.CallK(args[0], func(_ *moelua.State, res []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Int(res[0].Int() * 3)}, nil
		}, args[1:]...)
	}))
	addFn, err := s.DoString(`return function(x) return x + 7 end`)
	mustOK(t, err)
	ckFast, err := s.GetGlobal("ck_fast")
	mustOK(t, err)
	if vFast, err := s.Call1(ckFast, addFn[0], moelua.Int(5)); err != nil || !vFast.IsInt() || vFast.Int() != 36 {
		t.Fatalf("Call1(ck_fast) = (%v, %v), want 36", vFast, err)
	}

	var events []string
	mustOK(t, s.RegisterFunc("pcallk_h7", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		return nil, st.CallProtectedK(args[0], moelua.Nil(), func(_ *moelua.State, r []moelua.Value, err error) ([]moelua.Value, error) {
			events = append(events, "in_k")
			return append([]moelua.Value{moelua.Bool(err == nil)}, r...), nil
		})
	}))
	coFn, err := s.LoadString("=h7", `local function inner() coroutine.yield("mid"); return 42 end; return pcallk_h7(inner)`)
	mustOK(t, err)
	co, err := s.NewThread(coFn)
	mustOK(t, err)
	mustOK(t, co.SetHostHook(func(st *moelua.State, ev moelua.HookEvent, _ int) error {
		info, ok, ierr := st.GetStackInfo(0, "nS")
		if ierr != nil || !ok {
			return ierr
		}
		p := "call"
		if ev == moelua.HookReturn {
			p = "ret"
		}
		events = append(events, p+":"+info.What+":"+info.Name)
		return nil
	}, moelua.HookMaskCall|moelua.HookMaskRet, 0))
	_, y1, err := co.Resume()
	mustOK(t, err)
	r2, y2, err := co.Resume()
	mustOK(t, err)
	want := []string{"call:main:", "call:C:pcallk_h7", "call:Lua:", "call:C:yield", "ret:C:yield", "ret:Lua:", "in_k", "ret:C:pcallk_h7", "ret:main:"}
	if !y1 || y2 || len(r2) != 2 || !r2[0].IsTrue() || r2[1].Int() != 42 || !slices.Equal(events, want) {
		t.Fatalf("h7 mismatch: y1=%v y2=%v r2=%v events=%v", y1, y2, r2, events)
	}

	var hErr1, hErr2 error
	hFn, err := s.LoadString("=hy", `local x = 0; for i = 1, 5 do x = x + i end; return x`)
	mustOK(t, err)
	hCo, err := s.NewThread(hFn)
	mustOK(t, err)
	first := true
	mustOK(t, hCo.SetHostHook(func(st *moelua.State, _ moelua.HookEvent, _ int) error {
		if first {
			first = false
			hErr1 = st.Yield(moelua.Int(1))
			hErr2 = st.YieldK(contIdent)
			return st.Yield()
		}
		return nil
	}, moelua.HookMaskCount, 2))
	_, hy, err := hCo.Resume()
	mustOK(t, err)
	if hRes, hy2, err := hCo.Resume(); err != nil || !hy || hy2 || len(hRes) != 1 || hRes[0].Int() != 15 || hErr1 == nil || hErr2 == nil {
		t.Fatalf("hook yield mismatch: hy=%v hy2=%v res=%v err=%v err1=%v err2=%v", hy, hy2, hRes, err, hErr1, hErr2)
	}
}

func TestCoroutineContinuationDeferAndCloseScope(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()
	registerContHelper(t, s, "go_ck")

	mustOK(t, s.RegisterFunc("defer_yield", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		useK, fn := args[0].IsTrue(), args[1]
		defer func() {
			if !fn.IsNil() {
				if _, derr := st.Call(fn); derr != nil {
					t.Errorf("defer s.Call failed: %v", derr)
				}
			}
		}()
		if useK {
			return nil, st.YieldK(func(_ *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
				return []moelua.Value{moelua.Int(r[0].Int() * 2)}, nil
			}, moelua.Int(42))
		}
		return nil, st.Yield(moelua.Int(42))
	}))
	for _, mode := range []string{"dy", "dyk", "dck", "dpk"} {
		mustOK(t, s.RegisterFunc(mode, func(st *moelua.State, _ []moelua.Value) (r []moelua.Value, e error) {
			sc := st.OpenCloseScope()
			defer func() {
				rv, err := st.GetGlobal("_defer_res")
				if err == nil {
					_, err = sc.ToClose(rv)
				}
				if err != nil {
					t.Errorf("defer ToClose: %v", err)
				}
				e = sc.Close(e)
			}()
			fn, err := st.GetGlobal("_defer_work")
			if err != nil {
				return nil, err
			}
			switch mode {
			case "dy":
				return nil, st.Yield(moelua.Int(42))
			case "dyk":
				return nil, st.YieldK(contIdent, moelua.Int(42))
			case "dck":
				return nil, st.CallK(fn, contIdent)
			default:
				return nil, st.CallProtectedK(fn, moelua.Nil(), func(_ *moelua.State, res []moelua.Value, err error) ([]moelua.Value, error) { return res, err })
			}
		}))
	}

	expectedErr := errors.New("handled")
	mustOK(t, s.RegisterFunc("fail_handled", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) { return nil, expectedErr }))
	mustOK(t, s.RegisterFunc("outer_sync_scope", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		sc := st.OpenCloseScope()
		slot, err := sc.ToClose(args[0])
		if err != nil {
			return nil, err
		}
		r, err := st.Call(args[1], args[2:]...)
		if err != nil && !errors.Is(err, expectedErr) {
			return nil, err
		}
		if cerr := sc.CloseSlot(slot); cerr != nil {
			return nil, cerr
		}
		if err != nil {
			return []moelua.Value{moelua.Int(42)}, sc.Close(nil)
		}
		return r, sc.Close(nil)
	}))
	for _, kind := range []string{"sc_yk", "sc_ck", "sc_pk", "sc_nested"} {
		mustOK(t, s.RegisterFunc(kind, func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			sc := st.OpenCloseScope()
			var slot moelua.CloseSlot
			if !args[0].IsNil() {
				var err error
				if slot, err = sc.ToClose(args[0]); err != nil {
					return nil, err
				}
			}
			if kind == "sc_nested" {
				return nil, st.YieldK(func(st2 *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
					ret, cerr := st2.Call(r[0], r[1])
					if cerr != nil {
						return nil, cerr
					}
					return ret, sc.CloseSlot(slot)
				}, moelua.Int(1))
			}
			closeInK := func(_ *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
				if _, cerr := sc.ToClose(r[0]); cerr != nil {
					return nil, cerr
				}
				return r[1:], sc.Close(nil)
			}
			switch kind {
			case "sc_yk":
				return nil, st.YieldK(closeInK, moelua.Int(1))
			case "sc_ck":
				return nil, st.CallK(args[1], closeInK)
			default:
				return nil, st.CallProtectedK(args[1], moelua.Nil(), func(st2 *moelua.State, r []moelua.Value, err error) ([]moelua.Value, error) {
					if err != nil {
						return nil, err
					}
					return closeInK(st2, r)
				})
			}
		}))
	}
	mustOK(t, s.RegisterFunc("sc_interleave_co", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		scCo := st.OpenCloseScope()
		if _, err := scCo.ToClose(args[0]); err != nil {
			return nil, err
		}
		return nil, st.YieldK(func(st2 *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
			slotB2, cerr := scCo.ToClose(r[0])
			if cerr != nil {
				return nil, cerr
			}
			return nil, st2.YieldK(func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
				if cerr := scCo.CloseSlot(slotB2); cerr != nil {
					return nil, cerr
				}
				return []moelua.Value{moelua.Int(99)}, scCo.Close(nil)
			})
		})
	}))
	mustOK(t, s.RegisterFunc("sc_interleave_drive", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		regCopy := func(sc moelua.CloseScope, v moelua.Value) error {
			_, err := sc.ToClose(v)
			return err
		}
		scOuter := st.OpenCloseScope()
		slotA0, err := scOuter.ToClose(args[0])
		if err != nil {
			return nil, err
		}
		scMain := st.OpenCloseScope()
		for range 3 {
			if _, err = scMain.ToClose(args[1]); err != nil {
				return nil, err
			}
		}
		co := st.ThreadOf(args[6])
		if _, y, rerr := co.Resume(args[4]); rerr != nil || !y {
			if rerr == nil {
				rerr = errors.New("expected yield on resume 1")
			}
			return nil, rerr
		}
		if err = regCopy(scMain, args[2]); err != nil {
			return nil, err
		}
		if _, y, rerr := co.Resume(args[5]); rerr != nil || !y {
			if rerr == nil {
				rerr = errors.New("expected yield on resume 2")
			}
			return nil, rerr
		}
		if err = regCopy(scMain, args[3]); err != nil {
			return nil, err
		}
		if err = scMain.Close(nil); err != nil {
			return nil, err
		}
		if _, err = st.Call(args[7], moelua.Int(1)); err != nil {
			return nil, err
		}
		if r3, y, rerr := co.Resume(); rerr != nil || y || len(r3) != 1 || r3[0].Int() != 99 {
			if rerr == nil {
				rerr = errors.New("unexpected final resume result")
			}
			return nil, rerr
		}
		if _, err = st.Call(args[7], moelua.Int(2)); err != nil {
			return nil, err
		}
		if err = scOuter.CloseSlot(slotA0); err != nil {
			return nil, err
		}
		if err = scOuter.Close(nil); err != nil {
			return nil, err
		}
		if _, err = st.Call(args[7], moelua.Int(3)); err != nil {
			return nil, err
		}
		return nil, nil
	}))
	// Handling CloseSlot/Close errors (and pass-error / mid-close GC-table errors) in k preserves live r & error roots.
	mustOK(t, s.RegisterFunc("sc_handle_err", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		sc := st.OpenCloseScope()
		tok, err := sc.ToClose(args[0])
		if err != nil {
			return nil, err
		}
		if len(args) > 3 && !args[3].IsNil() {
			if _, err = sc.ToClose(args[3]); err != nil {
				return nil, err
			}
		}
		mode := args[2].Int()
		return nil, st.CallK(args[1], func(st2 *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
			switch mode {
			case 1:
				if err := st2.CheckStack(512, "k"); err != nil {
					return nil, err
				}
				var le *moelua.LuaError
				if cerr := sc.CloseSlot(tok); !errors.As(cerr, &le) || st2.FormatValue(le.Value()) != "boom" {
					return nil, errors.New("expected boom from CloseSlot")
				}
			case 2:
				passErr := errors.New("pass")
				if cerr := sc.Close(passErr); !errors.Is(cerr, passErr) {
					return nil, errors.New("expected pass from Close")
				}
			case 3:
				cerr := sc.Close(nil)
				var le *moelua.LuaError
				if !errors.As(cerr, &le) || !le.Value().IsTable() {
					return nil, errors.New("expected rooted table LuaError from partial Close")
				}
			default:
				var le *moelua.LuaError
				if cerr := sc.Close(nil); !errors.As(cerr, &le) || st2.FormatValue(le.Value()) != "boom" {
					return nil, errors.New("expected boom from Close")
				}
			}
			if err := st2.CollectGarbage(); err != nil {
				return nil, err
			}
			if err := st2.CollectGarbage(); err != nil {
				return nil, err
			}
			return append(r, moelua.Int(44)), nil
		})
	}))
	mustOK(t, s.RegisterFunc("sc_phantom_nested", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		scOuter := st.OpenCloseScope()
		scInner := st.OpenCloseScope()
		return nil, st.YieldK(func(st2 *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
			if _, cerr := scInner.ToClose(r[0]); cerr != nil {
				return nil, cerr
			}
			insp, gerr := st2.GetGlobal("_inspect_phantom")
			if gerr != nil {
				return nil, gerr
			}
			if _, cerr := st2.Call(insp, moelua.Int(1)); cerr != nil {
				return nil, cerr
			}
			if cerr := scInner.Close(nil); cerr != nil {
				return nil, cerr
			}
			if _, cerr := scOuter.ToClose(r[1]); cerr != nil {
				return nil, cerr
			}
			if _, cerr := st2.Call(insp, moelua.Int(2)); cerr != nil {
				return nil, cerr
			}
			return r[2:], nil
		}, moelua.Int(1))
	}))

	_, err := s.DoString(`
		local function grow(n) if n > 0 then return 1 + grow(n - 1) end return 0 end
		local cases = { nil, function() return tostring(1) end, function() return go_ck(function() return 1 end) end, function() return grow(80) end, function() collectgarbage() end }
		for _, useK in ipairs{true, false} do
			for i = 1, 5 do
				local co = coroutine.create(function() return defer_yield(useK, cases[i]) end)
				assert(select(2, coroutine.resume(co)) == 42 and select(2, coroutine.resume(co, 10)) == (useK and 20 or 10))
			end
		end

		local dclosed = 0
		_defer_res = setmetatable({}, { __close = function(_, e) assert(e == nil); dclosed = dclosed + 1 end })
		_defer_work = function() return 42 end
		for _, name in ipairs{"dy", "dyk", "dck", "dpk"} do
			for _, n in ipairs{0, 1} do
				dclosed = 0
				local co = coroutine.create(_G[name])
				local ok, v = coroutine.resume(co, table.unpack({1}, 1, n))
				assert(ok and v == 42)
				if coroutine.status(co) == "suspended" then ok, v = coroutine.resume(co, 10); assert(ok and v == 10) end
				assert(dclosed == 1 and coroutine.close(co) == true and dclosed == 1)
			end
		end

		local log = {}
		local function res(tag) return setmetatable({}, { __close = function() log[#log+1] = tag end }) end
		for _, withA in ipairs{true, false} do
			for _, fn in ipairs{sc_yk, sc_ck, sc_pk} do
				log = {}
				local co = coroutine.create(fn)
				assert(select(2, coroutine.resume(co, withA and res("A") or nil, function() return coroutine.yield(1) end)) == 1 and #log == 0)
				local ok, a, b = coroutine.resume(co, res("B"), 42, 43)
				local wantLog = withA and "B,A" or "B"
				assert(ok and a == 42 and b == 43 and table.concat(log, ",") == wantLog and coroutine.close(co) == true)
			end
		end

		local answer = function() return 42 end
		for _, f in ipairs{fail_handled, function() fail_handled() end, go_ck} do
			log = {}
			local ok, v = pcall(outer_sync_scope, res("outer"), f, answer)
			assert(ok and v == 42 and table.concat(log, ",") == "outer")
		end
		log = {}
		local co = coroutine.create(sc_nested)
		assert(select(2, coroutine.resume(co, res("nested"))) == 1 and #log == 0)
		local ok, v = coroutine.resume(co, go_ck, answer)
		assert(ok and v == 42 and table.concat(log, ",") == "nested" and coroutine.close(co) == true)

		-- Multi-coroutine interleaved + value-copy CloseScope registration & exact close timing.
		log = {}
		local wantStage, stages = { "A3,A2,A1,A1,A1", "A3,A2,A1,A1,A1,B2,B1", "A3,A2,A1,A1,A1,B2,B1,A0" }, 0
		local checkStage = function(step) stages = stages + 1; assert(step == stages and table.concat(log, ",") == wantStage[step]) end
		local coInter = coroutine.create(sc_interleave_co)
		sc_interleave_drive(res("A0"), res("A1"), res("A2"), res("A3"), res("B1"), res("B2"), coInter, checkStage)
		assert(stages == 3)

		-- Explicit CloseSlot/Close error handling in k keeps borrowed r live & GC-rooted, and roots closePreserve errors.
		for mode = 0, 3 do
			local w, sawPass, sawRoot = setmetatable({}, { __mode = "v" }), false, false
			local rOuter = setmetatable({}, { __close = function(_, e)
				if mode == 2 then
					sawPass = tostring(e):find("pass", 1, true) ~= nil
				elseif mode == 3 then
					e = nil
					collectgarbage("collect"); collectgarbage("collect")
					sawRoot = (w[2] ~= nil)
				else
					error("boom", 0)
				end
			end })
			local rInner
			if mode == 3 then
				rInner = setmetatable({}, { __close = function() local x = {}; w[2] = x; error(x, 0) end })
			end
			local t, n1, n2 = sc_handle_err(rOuter, function() local tbl = { tag = 7 }; w[1] = tbl; return tbl, 43 end, mode, rInner)
			assert(type(t) == "table" and t.tag == 7 and n1 == 43 and n2 == 44 and w[1] == t)
			assert((mode ~= 2 or sawPass) and (mode ~= 3 or sawRoot))
		end

		-- Multi-arg post-continuation ToClose + nested CloseScope across continuation (no phantom nils).
		local seenLocals, seenTransfer = {}, "?"
		function _inspect_phantom(step)
			local t = {}
			for i = 1, 6 do
				local n, lv = debug.getlocal(2, i)
				if not n then break end
				t[#t+1] = i .. ":" .. type(lv)
			end
			seenLocals[step] = table.concat(t, " ")
		end
		log = {}
		local cp = coroutine.create(sc_phantom_nested)
		debug.sethook(cp, function()
			local info = debug.getinfo(2, "rf")
			if info.func == sc_phantom_nested then seenTransfer = info.ftransfer .. ":" .. info.ntransfer end
		end, "r")
		assert(select(2, coroutine.resume(cp, "p1", "p2", "p3", "p4")) == 1)
		local pok, pv = coroutine.resume(cp, res("inner"), res("outer"), 42)
		assert(pok and pv == 42 and seenLocals[1] == "1:table 2:table 3:number 4:table" and seenLocals[2] == "1:table 2:table 3:number 4:table")
		assert(seenTransfer == "5:1" and table.concat(log, ",") == "inner,outer")
	`)
	mustOK(t, err)

	// Auto-close paths (hook, CallK, LoadReader error) must preserve outer CloseScope and free metadata.
	resOuter, err := s.DoString(`
		_auto_n = 0
		local function mk() return setmetatable({}, { __close = function() _auto_n = _auto_n + 1 end }) end
		_auto_outer, _auto_inner, _auto_child = mk(), mk(), function() return 42 end
		return _auto_outer, _auto_inner, _auto_child
	`)
	mustOK(t, err)
	mustOK(t, s.RegisterFunc("auto_callk", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		tmp := st.OpenCloseScope()
		if _, err := tmp.ToClose(resOuter[1]); err != nil {
			return nil, err
		}
		return nil, st.CallK(resOuter[2], nil)
	}))
	autoCallKFn, err := s.GetGlobal("auto_callk")
	mustOK(t, err)
	hookRes := func(st *moelua.State, _ moelua.HookEvent, _ int) error {
		tmp := st.OpenCloseScope()
		_, err := tmp.ToClose(resOuter[1])
		return err
	}
	loadAnswer := func(name, src string, onRead func() error) (moelua.Value, error) {
		readOnce := false
		return s.LoadReader(name, funcReader(func(p []byte) (int, error) {
			if readOnce {
				return 0, io.EOF
			}
			readOnce = true
			if err := onRead(); err != nil {
				return 0, err
			}
			return copy(p, src), io.EOF
		}))
	}
	for _, mode := range []string{"hook", "callk", "load_reader"} {
		outer := s.OpenCloseScope()
		slot, serr := outer.ToClose(resOuter[0])
		mustOK(t, serr)
		switch mode {
		case "hook":
			mustOK(t, s.SetHostHook(hookRes, moelua.HookMaskCall, 0))
			_, err = s.Call1(resOuter[2])
			mustOK(t, err)
			mustOK(t, s.SetHostHook(nil, 0, 0))
		case "callk":
			_, err = s.Call1(autoCallKFn)
			mustOK(t, err)
		case "load_reader":
			_, err = loadAnswer("=r", "", func() error {
				tmp := s.OpenCloseScope()
				if _, cerr := tmp.ToClose(resOuter[1]); cerr != nil {
					return cerr
				}
				return errors.New("reader boom")
			})
			if err == nil {
				t.Fatalf("LoadReader expected error")
			}
		}
		if cerr := outer.CloseSlot(slot); cerr != nil {
			t.Fatalf("mode %s: outer.CloseSlot failed: %v", mode, cerr)
		}
		if cerr := outer.Close(nil); cerr != nil {
			t.Fatalf("mode %s: outer.Close failed: %v", mode, cerr)
		}
	}
	// LoadReader closing pre-opened inner B (optionally leaving newer empty/filled C) must preserve live parent A.
	for _, withRes := range []bool{false, true} {
		for _, leaveC := range []bool{false, true} {
			outer := s.OpenCloseScope()
			slotA, serr := outer.ToClose(resOuter[0])
			mustOK(t, serr)
			inner := s.OpenCloseScope()
			if withRes {
				_, serr = inner.ToClose(resOuter[1])
				mustOK(t, serr)
			}
			var leaked moelua.CloseScope
			fn, lerr := loadAnswer("=swap", "return 42", func() error {
				if cerr := inner.Close(nil); cerr != nil {
					return cerr
				}
				if leaveC {
					leaked = s.OpenCloseScope()
					if withRes {
						if _, cerr := leaked.ToClose(resOuter[1]); cerr != nil {
							return cerr
						}
					}
				}
				return nil
			})
			mustOK(t, lerr)
			if leaveC {
				mustOK(t, leaked.Close(nil))
			}
			if got, cerr := s.Call1(fn); cerr != nil || got.Int() != 42 {
				t.Fatalf("LoadReader swap Call1 = (%v, %v), want 42", got, cerr)
			}
			if cerr := outer.CloseSlot(slotA); cerr != nil {
				t.Fatalf("withRes=%v leaveC=%v: outer.CloseSlot failed: %v", withRes, leaveC, cerr)
			}
			if cerr := outer.Close(nil); cerr != nil {
				t.Fatalf("withRes=%v leaveC=%v: outer.Close failed: %v", withRes, leaveC, cerr)
			}
		}
	}
	if n, gerr := s.GetGlobal("_auto_n"); gerr != nil || n.Int() != 13 {
		t.Fatalf("outer preservation close count = %v (err=%v), want 13", n, gerr)
	}
	// LoadReader success path must root newly compiled closure while reader TBC __close runs full GC.
	gcRes, err := s.DoString(`_load_gc_res = setmetatable({}, { __close = function() _auto_n = _auto_n + 1; collectgarbage("collect") end }); return _load_gc_res`)
	mustOK(t, err)
	loadedFn, err := loadAnswer("=loadok", "return 42", func() error {
		tmp := s.OpenCloseScope()
		_, cerr := tmp.ToClose(gcRes[0])
		return cerr
	})
	mustOK(t, err)
	if got, cerr := s.Call1(loadedFn); cerr != nil || got.Int() != 42 {
		t.Fatalf("Call1 after LoadReader TBC GC = (%v, %v), want 42", got, cerr)
	}
	mustOK(t, s.SetHostHook(hookRes, moelua.HookMaskCall, 0))
	for range 8 {
		_, err = s.Call1(autoCallKFn)
		mustOK(t, err)
	}
	mustOK(t, s.CollectGarbage())
	baseMeta := s.MemoryStats().Metadata
	for range 512 {
		_, err = s.Call1(autoCallKFn)
		mustOK(t, err)
	}
	mustOK(t, s.CollectGarbage())
	mustOK(t, s.SetHostHook(nil, 0, 0))
	if gotMeta := s.MemoryStats().Metadata; gotMeta != baseMeta {
		t.Fatalf("auto-close metadata leaked: base=%d got=%d", baseMeta, gotMeta)
	}
	if n, gerr := s.GetGlobal("_auto_n"); gerr != nil || n.Int() != 14+520*4 {
		t.Fatalf("auto-close total count = %v (err=%v), want %d", n, gerr, 14+520*4)
	}
	// Scattered CloseScope resources split across CallK must close with 0 Go heap allocations.
	var splitScope moelua.CloseScope
	var splitN int
	splitK := func(_ *moelua.State, r []moelua.Value) ([]moelua.Value, error) {
		if _, cerr := splitScope.ToClose(resOuter[0]); cerr != nil {
			return nil, cerr
		}
		return r, splitScope.Close(nil)
	}
	mustOK(t, s.RegisterFunc("split_cb", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		splitScope = st.OpenCloseScope()
		for range splitN {
			if _, cerr := splitScope.ToClose(resOuter[0]); cerr != nil {
				return nil, cerr
			}
		}
		return nil, st.CallK(resOuter[2], splitK)
	}))
	_, err = s.DoString(`_split_drv = function() return split_cb() end`)
	mustOK(t, err)
	splitDrv, err := s.GetGlobal("_split_drv")
	mustOK(t, err)
	for _, n := range []int{1, 16} {
		splitN = n
		one := func() {
			if v, cerr := s.Call1(splitDrv); cerr != nil || v.Int() != 42 {
				t.Fatalf("split_cb(%d) = (%v, %v), want 42", n, v, cerr)
			}
		}
		one()
		if allocs := testing.AllocsPerRun(200, one); allocs != 0 {
			t.Fatalf("scattered CloseScope(%d) allocs/run = %v, want 0", n+1, allocs)
		}
	}
}

func TestCoroutineSelfCloseIsolationAndResources(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()
	registerContHelper(t, s, "go_pk", "go_yk")

	mustOK(t, s.RegisterFunc("go_close_self", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		cur, _ := st.CurrentThread()
		return nil, cur.Close()
	}))
	mustOK(t, s.RegisterFunc("go_close_reenter", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		cur, _ := st.CurrentThread()
		other, swallow := st.ThreadOf(args[0]), args[1].IsTrue()
		defer func() {
			if r, y, e := other.Resume(); e != nil || !y || len(r) != 1 || r[0].Int() != 7 || other.StatusString() != "suspended" {
				t.Errorf("sibling coroutine corrupted: r=%v y=%v e=%v status=%s", r, y, e, other.StatusString())
			}
		}()
		if err := cur.Close(); !swallow {
			return nil, err
		}
		return nil, nil
	}))

	_, err := s.DoString(`
		local log = {}
		local function mk(id) return setmetatable({}, { __close = function(_, e) log[#log+1] = id .. ":" .. tostring(e) end }) end
		local co4 = coroutine.create(function()
			local _ <close> = mk("outer")
			pcall(function() local _ <close> = mk("mid"); go_pk(function() local _ <close> = mk("inner"); go_close_self(); log[#log+1] = "BAD" end) end)
			return 123
		end)
		local r4 = table.pack(coroutine.resume(co4))
		assert(r4.n == 1 and r4[1] == true and coroutine.status(co4) == "dead" and table.concat(log, "|") == "inner:nil|mid:nil|outer:nil")

		local log5 = {}
		local co5 = coroutine.create(function()
			local _ <close> = setmetatable({}, { __close = function(_, e) log5[#log5+1] = "c0:" .. tostring(e) end })
			local _ <close> = setmetatable({}, { __close = function(_, e) log5[#log5+1] = "c1:" .. tostring(e); go_close_self(); log5[#log5+1] = "BAD" end })
			local _ <close> = setmetatable({}, { __close = function(_, e) log5[#log5+1] = "c2:" .. tostring(e); error("close-err", 0) end })
			go_close_self()
		end)
		local r5 = table.pack(coroutine.resume(co5))
		assert(r5.n == 1 and r5[1] == true and coroutine.close(co5) == true and table.concat(log5, "|") == "c2:nil|c1:close-err|c0:nil")

		for _, swallow in ipairs{false, true} do
			local cleaned, leaked = false, false
			local inner = coroutine.create(function() coroutine.yield(7); return 8 end)
			local outer = coroutine.create(function()
				local _ <close> = setmetatable({}, { __close = function() cleaned = true end })
				go_close_reenter(inner, swallow); leaked = true; return 99
			end)
			local ro = table.pack(coroutine.resume(outer))
			assert(ro.n == 1 and ro[1] == true and cleaned and not leaked and coroutine.status(outer) == "dead")
			local ri, v = coroutine.resume(inner)
			assert(ri and v == 8 and coroutine.status(inner) == "dead")
		end
	`)
	mustOK(t, err)

	// O(1) Go stack depth for Go->Go CallK & CallProtectedK + C stack overflow at 201 (funcs rooted in _G).
	var measuredDepth int
	passPK := func(_ *moelua.State, r []moelua.Value, err error) ([]moelua.Value, error) { return r, err }
	for _, tc := range []struct {
		name string
		prot bool
	}{{"step_callk", false}, {"step_pcallk", true}} {
		mustOK(t, s.RegisterFunc(tc.name, func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if args[0].Int() == 0 {
				var pcs [512]uintptr
				measuredDepth = runtime.Callers(1, pcs[:])
				return []moelua.Value{moelua.Int(0)}, nil
			}
			fn, gerr := st.GetGlobal(tc.name)
			if gerr != nil {
				return nil, gerr
			}
			if tc.prot {
				return nil, st.CallProtectedK(fn, moelua.Nil(), passPK, moelua.Int(args[0].Int()-1))
			}
			return nil, st.CallK(fn, contIdent, moelua.Int(args[0].Int()-1))
		}))
	}
	stepFn, err := s.GetGlobal("step_callk")
	mustOK(t, err)
	pstepFn, err := s.GetGlobal("step_pcallk")
	mustOK(t, err)
	_, err = s.Call(stepFn, moelua.Int(10))
	mustOK(t, err)
	d10 := measuredDepth
	for _, fn := range []moelua.Value{stepFn, pstepFn} {
		measuredDepth = 0
		res, err := s.Call(fn, moelua.Int(190))
		if err != nil || len(res) != 1 || res[0].Int() != 0 || measuredDepth == 0 || measuredDepth > d10+8 {
			t.Fatalf("Go stack grew or failed: res=%v d10=%d d190=%d err=%v", res, d10, measuredDepth, err)
		}
	}
	if _, err = s.Call(stepFn, moelua.Int(201)); err == nil || !strings.Contains(err.Error(), "C stack overflow") {
		t.Fatalf("CallK(201) err = %v, want C stack overflow", err)
	}

	// Zero steady-state VM memory/metadata drift (incl. GC shrink of overflow contPool) + Template rejection.
	idFn, err := s.LoadString("=id", `return 1`)
	mustOK(t, err)
	mustOK(t, s.SetGlobal("_id_fn", idFn))
	msgh := func(_ *moelua.State, v moelua.Value) (moelua.Value, error) { return v, nil }
	mustOK(t, s.RegisterFunc("pkh_loop", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		fn, gerr := st.GetGlobal("_id_fn")
		if gerr != nil {
			return nil, gerr
		}
		return nil, st.CallProtectedKWithHandler(fn, msgh, passPK)
	}))
	loopChunk, err := s.LoadString("=loop", `for i = 1, 2000 do assert(pkh_loop() == 1) end`)
	mustOK(t, err)
	mustOK(t, s.SetGlobal("_loop_chunk", loopChunk))
	suspChunk, err := s.LoadString("=susp", `for i = 1, 40 do local co = coroutine.create(function() return go_yk(1) end); assert(select(2, coroutine.resume(co)) == 1); if i % 2 == 0 then coroutine.close(co) end end`)
	mustOK(t, err)
	mustOK(t, s.SetGlobal("_susp_chunk", suspChunk))
	_, err = s.Call(loopChunk)
	mustOK(t, err)
	_, err = s.Call(suspChunk)
	mustOK(t, err)
	mustOK(t, s.CollectGarbage())
	mustOK(t, s.CollectGarbage())
	baseMem, baseMeta := s.MemoryUsage(), s.MemoryStats().Metadata
	for range 3 {
		_, err = s.Call(loopChunk)
		mustOK(t, err)
		_, err = s.Call(suspChunk)
		mustOK(t, err)
	}
	mustOK(t, s.CollectGarbage())
	mustOK(t, s.CollectGarbage())
	if gotMem, gotMeta := s.MemoryUsage(), s.MemoryStats().Metadata; gotMem != baseMem || gotMeta != baseMeta {
		t.Fatalf("memory/metadata drifted: base=%d/%d got=%d/%d", baseMem, baseMeta, gotMem, gotMeta)
	}

	if _, err = moelua.NewTemplate(func(st *moelua.State) error {
		if err := st.RegisterFunc("suspend_k", func(s2 *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return nil, s2.YieldK(contIdent, moelua.Int(1))
		}); err != nil {
			return err
		}
		_, err := st.DoString(`_G.held_co = coroutine.create(function() return suspend_k() end); coroutine.resume(_G.held_co)`)
		return err
	}); err == nil || !strings.Contains(err.Error(), "host continuation") {
		t.Fatalf("NewTemplate with suspended host continuation = %v, want rejection", err)
	}

	// Real OOM during CallProtectedKWithHandler (pre-compiled & rooted before SetMemoryLimit).
	sMem := mustNewState(t)
	defer sMem.Close()
	entered, invoked := false, false
	mustOK(t, sMem.RegisterFunc("oom_pcallk", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		entered = true
		return nil, st.CallProtectedKWithHandler(args[0], msgh, func(_ *moelua.State, r []moelua.Value, err error) ([]moelua.Value, error) {
			invoked = true
			return r, err
		})
	}))
	driver, err := sMem.LoadString("=oom", `local f = function() return 1 end; return function() return oom_pcallk(f) end`)
	mustOK(t, err)
	runOOM, err := sMem.Call1(driver)
	mustOK(t, err)
	mustOK(t, sMem.SetGlobal("run_oom", runOOM))
	mustOK(t, sMem.CollectGarbage())
	sMem.SetMemoryLimit(sMem.MemoryUsage() + 64)
	_, err = sMem.Call(runOOM)
	if !entered || invoked {
		t.Fatalf("OOM did not exercise staging: entered=%v invoked=%v err=%v", entered, invoked, err)
	}
	if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
		t.Fatalf("OOM error kind = (%v, %v), err = %v", kind, ok, err)
	}
	// Real OOM must keep "not enough memory" across __close debug.setlocal (sync & yield).
	sMem.SetMemoryLimit(0)
	oomCloseFn, err := sMem.LoadString("=oom_close", `
		local outerErr
		local function f()
			local _ <close> = setmetatable({}, { __close = function(_, e) outerErr = e end })
			local _ <close> = setmetatable({}, { __close = function()
				debug.setlocal(2, 5, "replaced")
				if coroutine.isyieldable() then coroutine.yield("paused") end
			end })
			return string.rep("a", 1024 * 1024)
		end
		local ok1, e1 = pcall(f)
		assert(ok1 == false and e1 == "not enough memory" and outerErr == "not enough memory")
		outerErr = nil
		local co = coroutine.create(function() return pcall(f) end)
		assert(select(2, coroutine.resume(co)) == "paused")
		local rok, ok2, e2 = coroutine.resume(co)
		assert(rok and ok2 == false and e2 == "not enough memory" and outerErr == "not enough memory")
	`)
	mustOK(t, err)
	mustOK(t, sMem.SetGlobal("_oom_close", oomCloseFn))
	mustOK(t, sMem.CollectGarbage())
	sMem.SetMemoryLimit(sMem.MemoryUsage() + 65536)
	_, err = sMem.Call(oomCloseFn)
	mustOK(t, err)
	sMem.SetMemoryLimit(0)
	if okRes, err := sMem.DoString(`return 1 + 2`); err != nil || len(okRes) != 1 || okRes[0].Int() != 3 {
		t.Fatalf("State broken after OOM: res=%v err=%v", okRes, err)
	}
}
