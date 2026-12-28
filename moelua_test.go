package moelua_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/yuchanns/moelua"
	"github.com/yuchanns/moelua/compiler"
)

func mustNewState(t testing.TB, opts ...moelua.Option) *moelua.State {
	t.Helper()
	s, err := moelua.New(opts...)
	if err != nil {
		t.Fatalf("moelua.New failed: %v", err)
	}
	return s
}

func TestPublicAPIQuickstart(t *testing.T) {
	var out bytes.Buffer
	s := mustNewState(t, moelua.WithOutput(&out))
	defer s.Close()

	if err := s.RegisterFunc("add", func(s *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		a, _ := args[0].ToInt()
		b, _ := args[1].ToInt()
		return []moelua.Value{moelua.Int(a + b)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc1("fast_mul", func(s *moelua.State, args []moelua.Value) (moelua.Value, error) {
		a, _ := args[0].ToInt()
		b, _ := args[1].ToInt()
		return moelua.Int(a * b), nil
	}); err != nil {
		t.Fatal(err)
	}

	tbl, err := s.NewTable(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	greeting, err := s.NewString("hello")
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.SetString("greeting", greeting); err != nil {
		t.Fatal(err)
	}
	if err := tbl.SetInt(1, moelua.Int(42)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGlobal("cfg", tbl.Value()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(nil); err == nil {
		t.Fatalf("expected error on Load(nil)")
	}

	res, err := s.DoString(`
		print(cfg.greeting, add(cfg[1], 8))
		assert(fast_mul(6, 7) == 42)
		return add(100, 23), "done"
	`)
	if err != nil {
		t.Fatalf("DoString failed: %v", err)
	}
	if out.String() != "hello\t50\n" {
		t.Fatalf("unexpected output: %q", out.String())
	}
	if len(res) != 2 || res[0].Int() != 123 || s.FormatValue(res[1]) != "done" {
		t.Fatalf("unexpected results: %v", res)
	}
}

func TestPublicAPIPinHandleGCAnchoring(t *testing.T) {
	// Go-held Lua values anchored via State.Pin survive Arena GC & weak-value tables,
	// and are collected promptly once Handle.Release is called.
	s := mustNewState(t)
	defer s.Close()

	res, err := s.DoString(`
		weak = setmetatable({}, {__mode = "v"})
		finalized = false
		local obj = setmetatable({ tag = "anchored" }, {
			__gc = function() finalized = true end,
		})
		weak[1] = obj
		return obj
	`)
	if err != nil {
		t.Fatalf("setup failed: %v", err)
	}
	h, err := s.Pin(res[0])
	if err != nil {
		t.Fatalf("Pin failed: %v", err)
	}

	// Object is unreachable from Lua globals, ONLY anchored by Go Handle h!
	s.CollectGarbage()
	if _, err := s.DoString(`assert(weak[1] ~= nil and weak[1].tag == "anchored" and not finalized)`); err != nil {
		t.Fatalf("pinned value should survive GC: %v", err)
	}
	if s.FormatValue(s.TableOf(h.Value()).GetString("tag")) != "anchored" {
		t.Fatalf("handle value mismatch")
	}

	// Releasing handle allows GC to clear weak table, fire __gc finalizer, and reclaim pin table!
	h.Release()
	h.Release() // idempotent
	if !h.Value().IsNil() {
		t.Fatalf("released handle must return nil")
	}
	s.CollectGarbage()
	if _, err := s.DoString(`assert(weak[1] == nil and finalized == true)`); err != nil {
		t.Fatalf("released value should be collected: %v", err)
	}

	// Pin/PinAll enforce SetMemoryLimit with typed ErrorMemory and keep batches rooted across growth.
	s.CollectGarbage()
	s.SetMemoryLimit(s.MemoryUsage())
	if hOOM, err := s.Pin(moelua.Int(1)); hOOM != nil {
		t.Fatalf("expected nil handle on Pin OOM, got %v err=%v", hOOM, err)
	} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
		t.Fatalf("expected ErrorMemory on Pin OOM, got %v", err)
	}
	if hs, err := s.PinAll(moelua.Int(1), moelua.Int(2)); hs != nil {
		t.Fatalf("expected nil handles on PinAll OOM, got %v err=%v", hs, err)
	} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
		t.Fatalf("expected ErrorMemory on PinAll OOM, got %v", err)
	}
	s.SetMemoryLimit(0)
	if _, err := s.NewString(strings.Repeat("z", 8192)); err != nil {
		t.Fatal(err)
	}
	pair, err := s.DoString(`return {11}, {42}`)
	if err != nil {
		t.Fatal(err)
	}
	s.SetMemoryLimit(s.MemoryUsage())
	hs, err := s.PinAll(pair...)
	s.SetMemoryLimit(0)
	if err != nil || len(hs) != 2 {
		t.Fatalf("PinAll under reclaimable limit failed: hs=%v err=%v", hs, err)
	}
	s.CollectGarbage()
	if s.TableOf(hs[0].Value()).GetInt(1).Int() != 11 || s.TableOf(hs[1].Value()).GetInt(1).Int() != 42 {
		t.Fatalf("PinAll lost batch values across emergency GC")
	}
	for _, ph := range hs {
		ph.Release()
	}
}

func TestPublicAPISharedChunkParallelStates(t *testing.T) {
	// Immutable *Chunk compiled once and executed concurrently across 8 independent States
	// on 8 goroutines (each State strictly single-goroutine).
	chunk, err := moelua.Compile("=shared", `
		local longkey = string.rep("k", 60)
		local t = { [longkey] = ... }
		local sum = 0
		for i = 1, 200 do
			sum = sum + i + t[longkey]
		end
		-- Mutate stdlib on this State to prove complete State isolation!
		math.sin = function() return -999 end
		math.custom_field = t[longkey]
		return sum, math.custom_field
	`)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	dumped, err := chunk.Dump(false)
	if err != nil {
		t.Fatalf("Dump: %v", err)
	}
	reloaded, err := moelua.LoadChunk(dumped)
	if err != nil {
		t.Fatalf("LoadChunk: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 20 {
				s, err := moelua.New()
				if err != nil {
					errs <- err
					return
				}
				ch := chunk
				if iter%2 == 1 {
					ch = reloaded
				}
				fn, err := s.Load(ch)
				if err != nil {
					errs <- err
					s.Close()
					return
				}
				arg := int64(id*10 + iter)
				res, err := s.Call(fn, moelua.Int(arg))
				if err != nil {
					errs <- err
					s.Close()
					return
				}
				want := int64(200*201/2) + 200*arg
				if len(res) != 2 || res[0].Int() != want || res[1].Int() != arg {
					errs <- fmt.Errorf("goroutine %d iter %d: got %v want %d/%d", id, iter, res, want, arg)
					s.Close()
					return
				}
				s.Close()
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Verify fresh State still has unmodified math.sin and no math.custom_field!
	s := mustNewState(t)
	defer s.Close()
	if _, err := s.DoString(`assert(math.sin(0) == 0.0 and math.custom_field == nil)`); err != nil {
		t.Fatalf("template isolation broken: %v", err)
	}
}

func TestPublicAPIFSModuleLoaderAndCustomSearcher(t *testing.T) {
	binChunk, err := moelua.Compile("=binmod", `return { kind = "bytecode", val = 99 }`)
	if err != nil {
		t.Fatal(err)
	}
	binBytes, err := binChunk.Dump(true)
	if err != nil {
		t.Fatal(err)
	}

	fs1 := fstest.MapFS{
		"utils/math.lua":  {Data: []byte("\xEF\xBB\xBF#!/usr/bin/env lua\nreturn { add = function(a, b) return a + b end, src = 'fs1' }\n")},
		"pkg/init.lua":    {Data: []byte(`return { name = "pkg-init" }`)},
		"binmod.lua":      {Data: binBytes},
		"scripts/app.lua": {Data: []byte(`return "from-custom-path"`)},
	}
	fs2 := fstest.MapFS{
		"utils/math.lua": {Data: []byte(`return { src = 'fs2' }`)},
		"only_fs2.lua":   {Data: []byte(`return "layer2"`)},
	}

	s := mustNewState(t, moelua.WithNoEnv(), moelua.WithFS(fs1), moelua.WithFS(fs2))
	defer s.Close()

	s.CollectGarbage()
	beforeSearcher := s.Raw().ArenaStats()
	if err := s.AddSearcher("virtual", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		name := st.FormatValue(args[0])
		if name == "virtual.cfg" {
			loader, err := st.NewFunc("virtual_loader", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
				tbl, err := st.NewTable(0, 1)
				if err != nil {
					return nil, err
				}
				moduleMode, err := st.NewString("embedded")
				if err != nil {
					return nil, err
				}
				_ = tbl.SetString("mode", moduleMode)
				return []moelua.Value{tbl.Value()}, nil
			})
			if err != nil {
				return nil, err
			}
			loaderData, err := st.NewString(":virtual:")
			if err != nil {
				return nil, err
			}
			return []moelua.Value{loader, loaderData}, nil
		}
		searcherMessage, err := st.NewString("no virtual module '" + name + "'")
		if err != nil {
			return nil, err
		}
		return []moelua.Value{searcherMessage}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if delta := s.Raw().ArenaStats().GoRefsLive - beforeSearcher.GoRefsLive; delta != 1 {
		t.Fatalf("AddSearcher allocated %d GoRefs (callables), want 1", delta)
	}

	res, err := s.DoString(`
		-- First WithFS layer wins over second layer; BOM + shebang supported.
		local m, p1 = require("utils.math")
		assert(m.add(20, 22) == 42 and m.src == "fs1" and p1 == "utils/math.lua")

		-- Package init.lua resolution.
		local p, p2 = require("pkg")
		assert(p.name == "pkg-init" and p2 == "pkg/init.lua")

		-- Second WithFS layer fallback.
		local l2 = require("only_fs2")
		assert(l2 == "layer2")

		-- Binary chunk (.luac) loaded from fs.FS.
		local bm = require("binmod")
		assert(bm.kind == "bytecode" and bm.val == 99)

		-- package.preload takes precedence over fs.FS.
		package.preload["only_fs2_pre"] = function() return "preloaded" end
		assert(require("only_fs2_pre") == "preloaded")

		-- Custom package.path prefix works with fs.FS.
		package.path = "scripts/?.lua;" .. package.path
		assert(require("app") == "from-custom-path")

		-- Path traversal rejected cleanly.
		local ok, err = pcall(require, "../escape")
		assert(not ok and tostring(err):find("not found"))

		-- Custom Go searcher via AddSearcher.
		local vc, extra = require("virtual.cfg")
		assert(vc.mode == "embedded" and extra == ":virtual:")
		return "ok"
	`)
	if err != nil {
		t.Fatalf("DoString failed: %v", err)
	}
	if len(res) != 1 || s.FormatValue(res[0]) != "ok" {
		t.Fatalf("unexpected res: %v", res)
	}
}

func TestPublicAPINilAndPostCloseSafety(t *testing.T) {
	// Nil receivers must never panic.
	var nilState *moelua.State
	nilState.Close()
	nilState.SetOutput(nil)
	nilState.SetErrorOutput(nil)
	nilState.SetWarnings(true)
	nilState.SetWarnFunc(func(string, bool) {})
	nilState.Warning("ignored", false)
	nilState.SetMemoryLimit(100)
	nilState.CollectGarbage()
	if err := nilState.AddFS(nil); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("AddFS on nil state = %v, want ErrStateClosed", err)
	}
	if err := nilState.AddSearcher("x", nil); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("AddSearcher on nil state = %v, want ErrStateClosed", err)
	}
	nilState.RegisterFunc("x", nil)
	nilState.RegisterFunc1("x", nil)
	nilState.SetGlobal("x", moelua.Int(1))
	if nilState.Raw() != nil || nilState.MemoryUsage() != 0 {
		t.Fatalf("unexpected non-zero nil State getters")
	}
	if v, err := nilState.GetGlobal("x"); !v.IsNil() || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("GetGlobal on nil state: %v, %v", v, err)
	}
	if nilState.TableOf(moelua.Nil()) != nil {
		t.Fatalf("expected nil table from nil State")
	}
	if h, err := nilState.Pin(moelua.Nil()); h != nil || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("Pin on nil State = (%v, %v), want (nil, ErrStateClosed)", h, err)
	}
	if v, err := nilState.NewString("x"); !v.IsNil() || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("String on nil state: %v, %v", v, err)
	}
	if v, err := nilState.NewUserdata(1); !v.IsNil() || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("NewUserdata on nil state: %v, %v", v, err)
	}
	if v, err := nilState.NewTable(0, 0); v != nil || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("NewTable on nil state: %v, %v", v, err)
	}

	if _, err := nilState.DoString("return 1"); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on nil State.DoString, got %v", err)
	}
	if _, err := nilState.Call(moelua.Nil()); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on nil State.Call, got %v", err)
	}

	var nilTbl *moelua.Table
	if !nilTbl.Value().IsNil() || nilTbl.Raw() != nil || nilTbl.Len() != 0 || !nilTbl.GetInt(1).IsNil() || !nilTbl.GetString("k").IsNil() {
		t.Fatalf("unexpected non-zero nil Table getters")
	}
	if err := nilTbl.SetInt(1, moelua.Int(1)); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on nil Table.SetInt, got %v", err)
	}

	var nilChunk *moelua.Chunk
	if nilChunk.Proto() != nil {
		t.Fatalf("expected nil Proto")
	}
	if _, err := nilChunk.Dump(false); err == nil {
		t.Fatalf("expected error on nil Chunk.Dump")
	}

	var nilHandle *moelua.Handle
	nilHandle.Release()
	if !nilHandle.Value().IsNil() {
		t.Fatalf("expected Nil on nil Handle")
	}

	// Post-Close guards on real State, Table, and Handle.
	s := mustNewState(t)
	tbl, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = tbl.SetString("k", moelua.Int(7))
	h, err := s.Pin(tbl.Value())
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s.Close() // idempotent
	s.SetWarnings(true)
	s.SetWarnFunc(func(string, bool) { t.Fatalf("WarnFunc must not run after Close") })
	s.Warning("ignored", false)
	if h2, err := s.Pin(moelua.Int(1)); h2 != nil || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("Pin on closed State = (%v, %v), want (nil, ErrStateClosed)", h2, err)
	}

	if s.Raw() != nil {
		t.Fatalf("expected nil Raw() after Close")
	}
	if _, err := s.DoString("return 1"); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed after Close, got %v", err)
	}
	if _, err := s.Load(nil); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on Load after Close, got %v", err)
	}
	if err := tbl.SetString("k", moelua.Int(8)); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on Table.SetString after Close, got %v", err)
	}
	if !tbl.GetString("k").IsNil() || !h.Value().IsNil() {
		t.Fatalf("expected Nil from Table/Handle after State.Close")
	}
	h.Release() // safe after Close

	// Nil/closed guards on Thread and new metatable/preload/iteration methods.
	var nilTh *moelua.Thread
	if !nilTh.Value().IsNil() || nilTh.Raw() != nil || nilTh.Status() != moelua.ThreadDead || nilTh.StatusString() != "dead" {
		t.Fatalf("unexpected nil Thread getters")
	}
	if _, _, err := nilTh.Resume(); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on nil Thread.Resume, got %v", err)
	}
	if err := nilTh.Close(); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on nil Thread.Close, got %v", err)
	}
	if err := s.Preload("m", nil); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.Preload, got %v", err)
	}
	if _, err := s.NewThread(moelua.Nil()); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.NewThread, got %v", err)
	}
	if err := tbl.ForEach(func(_, _ moelua.Value) error { return nil }); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed Table.ForEach, got %v", err)
	}
	if _, err := s.GetTable(moelua.Nil(), moelua.Nil()); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.GetTable, got %v", err)
	}
	if _, err := s.Arith(moelua.ArithAdd, moelua.Int(1), moelua.Int(2)); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.Arith, got %v", err)
	}
	if _, err := s.Compare(moelua.CompareEQ, moelua.Int(1), moelua.Int(1)); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.Compare, got %v", err)
	}
	if _, err := s.Concat(moelua.Int(1), moelua.Int(2)); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.Concat, got %v", err)
	}
	if _, err := s.Len(moelua.Nil()); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.Len, got %v", err)
	}
	if _, err := s.LenInt(moelua.Nil()); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.LenInt, got %v", err)
	}
	closedSc := s.OpenCloseScope()
	if _, err := closedSc.ToClose(moelua.Nil()); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed CloseScope.ToClose, got %v", err)
	}
	if err := closedSc.CloseSlot(moelua.CloseSlot{}); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed CloseScope.CloseSlot, got %v", err)
	}
	if err := closedSc.Close(nil); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed CloseScope.Close, got %v", err)
	}
}

func TestMetatablesAndTypedUserdata(t *testing.T) {
	type counter struct{ n int64 }

	s := mustNewState(t)
	defer s.Close()

	mt, created, err := s.NewMetatable("moelua.Counter")
	if err != nil {
		t.Fatal(err)
	}
	if !created || mt == nil {
		t.Fatalf("expected new metatable created=true")
	}
	mt2, created2, err := s.NewMetatable("moelua.Counter")
	if err != nil {
		t.Fatal(err)
	}
	if created2 || mt2.Raw() != mt.Raw() {
		t.Fatalf("expected second NewMetatable to return existing table")
	}
	if got, err := s.GetMetatableByName("moelua.Counter"); err != nil || got == nil || got.Raw() != mt.Raw() {
		t.Fatalf("GetMetatableByName mismatch: got=%v err=%v", got, err)
	}
	if name := mt.GetString("__name"); !name.IsString() || s.FormatValue(name) != "moelua.Counter" {
		t.Fatalf("expected __name='moelua.Counter', got %v", name)
	}

	// A real non-table registry entry (truthy 123) is a conflict and stays untouched;
	// the falsy false path is covered through the virtual registry below.
	if _, err := s.DoString(`debug.getregistry()["conflict.num"] = 123`); err != nil {
		t.Fatal(err)
	}
	if cmt, ccreated, cerr := s.NewMetatable("conflict.num"); cerr == nil || cmt != nil || ccreated {
		t.Fatalf("NewMetatable(conflict.num) = (%v, %v, %v), want conflict error", cmt, ccreated, cerr)
	}
	if _, err := s.DoString(`assert(debug.getregistry()["conflict.num"] == 123)`); err != nil {
		t.Fatalf("NewMetatable conflict mutated registry: %v", err)
	}

	// Registry __index / __newindex metamethods are honored across NewMetatable, GetMetatableByName,
	// TestUserdata, and CheckUserdata, and callback errors propagate directly.
	if _, err := s.DoString(`
		local shadow = { ["mm.false"] = false }
		setmetatable(debug.getregistry(), {
			__index = function(_, k) if k == "mm.geterr" then error("reg_get_err") end; return shadow[k] end,
			__newindex = function(_, k, v) if k == "mm.seterr" then error("reg_set_err") end; shadow[k] = v end,
		})
	`); err != nil {
		t.Fatal(err)
	}
	if vmt, created, err := s.NewMetatable("mm.false"); err == nil || created || vmt != nil {
		t.Fatalf("NewMetatable(mm.false) = (%v, %v, %v), want conflict error", vmt, created, err)
	}
	smt, created, err := s.NewMetatable("mm.shadow")
	if err != nil || !created || smt == nil {
		t.Fatalf("NewMetatable(mm.shadow) = (%v, %v, %v)", smt, created, err)
	}
	if got, err := s.GetMetatableByName("mm.shadow"); err != nil || got == nil || got.Raw() != smt.Raw() {
		t.Fatalf("GetMetatableByName(mm.shadow) = (%v, %v)", got, err)
	}
	sud, err := s.NewUserdataWithMeta(42, smt)
	mustOK(t, err)
	if v, ok, err := s.TestUserdata[int](sud, "mm.shadow"); err != nil || !ok || v != 42 {
		t.Fatalf("TestUserdata(mm.shadow) = (%v, %v, %v)", v, ok, err)
	}
	if v, err := s.CheckUserdata[int]([]moelua.Value{sud}, 1, "mm.shadow"); err != nil || v != 42 {
		t.Fatalf("CheckUserdata(mm.shadow) = (%v, %v)", v, err)
	}
	if _, _, err := s.NewMetatable("mm.seterr"); err == nil || !strings.Contains(err.Error(), "reg_set_err") {
		t.Fatalf("NewMetatable(mm.seterr) err = %v", err)
	}
	if _, err := s.GetMetatableByName("mm.geterr"); err == nil || !strings.Contains(err.Error(), "reg_get_err") {
		t.Fatalf("GetMetatableByName(mm.geterr) err = %v", err)
	}
	if _, err := s.CheckUserdata[int]([]moelua.Value{sud}, 1, "mm.geterr"); err == nil || !strings.Contains(err.Error(), "reg_get_err") {
		t.Fatalf("CheckUserdata(mm.geterr) err = %v", err)
	}
	if _, err := s.DoString(`setmetatable(debug.getregistry(), nil)`); err != nil {
		t.Fatal(err)
	}

	methods, err := s.NewTable(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	incrementFunc, err := s.NewFunc1("inc", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		c, ok, err := st.TestUserdata[*counter](args[0], "moelua.Counter")
		if err != nil {
			return moelua.Nil(), err
		}
		if !ok {
			return moelua.Nil(), errors.New("expected Counter")
		}
		delta := int64(1)
		if len(args) >= 2 {
			if d, ok := args[1].ToInt(); ok {
				delta = d
			}
		}
		c.n += delta
		return moelua.Int(c.n), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = methods.SetString("inc", incrementFunc)
	_ = mt.SetString("__index", methods.Value())

	finalized := int64(0)
	finalizer, err := s.NewFunc1("gc", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
		if c, ok, err := st.TestUserdata[*counter](args[0], "moelua.Counter"); err == nil && ok && c != nil {
			finalized = c.n
		}
		return moelua.Nil(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = mt.SetString("__gc", finalizer)

	ud, err := s.NewUserdataWithMeta(&counter{n: 10}, mt)
	if err != nil {
		t.Fatalf("NewUserdataWithMeta: %v", err)
	}
	if gotMT := s.GetMetatable(ud); gotMT == nil || gotMT.Raw() != mt.Raw() {
		t.Fatalf("GetMetatable(ud) mismatch")
	}
	if _, ok, err := s.TestUserdata[*counter](ud, "other.Type"); err != nil || ok {
		t.Fatalf("TestUserdata should reject mismatched metatable name: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.TestUserdata[string](ud, "moelua.Counter"); err != nil || ok {
		t.Fatalf("TestUserdata should reject mismatched Go payload type: ok=%v err=%v", ok, err)
	}
	nilUD, err := s.NewUserdataWithMeta(nil, mt)
	mustOK(t, err)
	noMetaNilUD, err := s.NewUserdata(nil)
	mustOK(t, err)
	typedNilUD, err := s.NewUserdataWithMeta((*counter)(nil), mt)
	mustOK(t, err)
	if _, ok, err := s.TestUserdata[*counter](nilUD, "moelua.Counter"); err != nil || ok {
		t.Fatal("TestUserdata[*counter] should reject untyped nil payload")
	}
	if got, ok, err := s.TestUserdata[any](nilUD, "moelua.Counter"); err != nil || !ok || got != nil {
		t.Fatalf("TestUserdata[any](nilUD) = (%v, %v, %v), want (nil, true, nil)", got, ok, err)
	}
	if _, ok, err := s.TestUserdata[any](nilUD, "other.Type"); err != nil || ok {
		t.Fatal("TestUserdata[any] should reject mismatched metatable")
	}
	if _, ok, err := s.TestUserdata[any](noMetaNilUD, "moelua.Counter"); err != nil || ok {
		t.Fatal("TestUserdata[any] should reject userdata without metatable")
	}
	if got, ok, err := s.TestUserdata[*counter](typedNilUD, "moelua.Counter"); err != nil || !ok || got != nil {
		t.Fatalf("TestUserdata[*counter](typedNilUD) = (%v, %v, %v), want (nil, true, nil)", got, ok, err)
	}
	if got, ok, err := s.TestUserdata[any](ud, "moelua.Counter"); err != nil || !ok || got.(*counter).n != 10 {
		t.Fatalf("TestUserdata[any] = (%v, %v, %v), want (*counter{10}, true, nil)", got, ok, err)
	}

	// Ordinary host userdata payload read/write without requiring a named metatable.
	if got, ok := s.UserdataData[*counter](ud); !ok || got.n != 10 {
		t.Fatalf("UserdataData[*counter](ud) = (%v, %v)", got, ok)
	}
	if got, ok := s.UserdataData[any](noMetaNilUD); !ok || got != nil {
		t.Fatalf("UserdataData[any](noMetaNilUD) = (%v, %v), want (nil, true)", got, ok)
	}
	if _, ok := s.UserdataData[*counter](noMetaNilUD); ok {
		t.Fatal("UserdataData[*counter](noMetaNilUD) should return false")
	}
	for _, nonHost := range []moelua.Value{moelua.Int(1), moelua.LightUserdata(7)} {
		if _, ok := s.UserdataData[any](nonHost); ok {
			t.Fatalf("UserdataData[any](%v) should return false", nonHost)
		}
	}
	mustOK(t, s.SetUserdataData(noMetaNilUD, "attached"))
	if got, ok := s.UserdataData[string](noMetaNilUD); !ok || got != "attached" {
		t.Fatalf("UserdataData[string] = (%q, %v), want (attached, true)", got, ok)
	}
	mustOK(t, s.SetUserdataData(noMetaNilUD, nil))
	if got, ok := s.UserdataData[any](noMetaNilUD); !ok || got != nil {
		t.Fatalf("UserdataData[any] after clear = (%v, %v)", got, ok)
	}
	if err := s.SetUserdataData(moelua.LightUserdata(7), "x"); err == nil || !strings.Contains(err.Error(), "light userdata") {
		t.Fatalf("SetUserdataData(LightUserdata) err = %v", err)
	}

	// VM-internal userdata (io file, string.gmatch state) must stay isolated from host payload APIs.
	intRes, err := s.DoString(`F = assert(io.tmpfile()); G = string.gmatch("ab", "."); local _, gu = debug.getupvalue(G, 3); return F, gu`)
	mustOK(t, err)
	fileUD, gmatchUD := intRes[0], intRes[1]
	if _, ok, err := s.TestUserdata[any](fileUD, "FILE*"); err != nil || ok {
		t.Fatal("TestUserdata[any] must not expose internal FILE* payload")
	}
	for _, iv := range []moelua.Value{fileUD, gmatchUD} {
		if _, ok := s.UserdataData[any](iv); ok {
			t.Fatal("UserdataData[any] must not expose VM-internal userdata")
		}
		if err := s.SetUserdataData(iv, "hijack"); err == nil {
			t.Fatal("SetUserdataData must reject VM-internal userdata")
		}
	}
	_, err = s.DoString(`assert(io.type(F) == "file" and F:write("ok") == F and G() == "a"); F:close()`)
	mustOK(t, err)

	var nilState *moelua.State
	if _, ok, err := nilState.TestUserdata[*counter](ud, "moelua.Counter"); ok || !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("nil State.TestUserdata = (ok=%v, err=%v), want (false, ErrStateClosed)", ok, err)
	}
	if _, ok := nilState.UserdataData[any](ud); ok {
		t.Fatal("nil State.UserdataData should return false")
	}
	if err := nilState.SetUserdataData(ud, "x"); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("nil State.SetUserdataData err = %v, want ErrStateClosed", err)
	}
	if err := s.SetGlobal("c", ud); err != nil {
		t.Fatal(err)
	}

	res, err := s.DoString(`return c:inc(), c:inc(5), tostring(c):find("moelua.Counter", 1, true) ~= nil`)
	if err != nil {
		t.Fatalf("DoString: %v", err)
	}
	if res[0].Int() != 11 || res[1].Int() != 16 || !res[2].IsTrue() {
		t.Fatalf("unexpected userdata method results: %v", res)
	}

	// Verify __gc triggers on CollectGarbage once unreferenced.
	if err := s.SetGlobal("c", moelua.Nil()); err != nil {
		t.Fatal(err)
	}
	s.CollectGarbage()
	if finalized != 16 {
		t.Fatalf("expected __gc finalizer to observe counter=16, got %d", finalized)
	}

	// Verify Table.SetMetatable / Table.Metatable and cross-State rejection.
	tbl, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.SetMetatable(mt); err != nil {
		t.Fatalf("Table.SetMetatable: %v", err)
	}
	if tbl.Metatable() == nil || tbl.Metatable().Raw() != mt.Raw() {
		t.Fatalf("Table.Metatable mismatch")
	}
	if err := tbl.SetMetatable(nil); err != nil || tbl.Metatable() != nil {
		t.Fatalf("clearing Table metatable failed: err=%v mt=%v", err, tbl.Metatable())
	}

	other := mustNewState(t)
	defer other.Close()
	otherMT, err := other.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMetatable(tbl.Value(), otherMT); err == nil {
		t.Fatalf("expected cross-State SetMetatable error")
	}
}

func TestUserdataUVLightTokenAndGC(t *testing.T) {
	// 1. Multi-uservalue Go API, Lua debug.{get,set}uservalue parity, and LightUserdata tokens.
	t.Run("uv_and_light_tokens", func(t *testing.T) {
		s := mustNewState(t)
		defer s.Close()

		u0, err := s.NewUserdataUV("zero", 0)
		mustOK(t, err)
		if _, ok := s.GetUserValue(u0, 1); ok || s.SetUserValue(u0, 1, moelua.Int(1)) {
			t.Fatal("0-uvalue userdata must reject index 1")
		}

		u, err := s.NewUserdataUV("multi", 3)
		mustOK(t, err)
		mustOK(t, s.SetGlobal("U", u))
		for _, bad := range []int{-1, 0, 4} {
			if v, ok := s.GetUserValue(u, bad); ok || !v.IsNil() || s.SetUserValue(u, bad, moelua.Int(1)) {
				t.Fatalf("out-of-range uservalue index %d unexpectedly succeeded", bad)
			}
		}
		tbl, err := s.NewTable(0, 1)
		mustOK(t, err)
		mustOK(t, tbl.SetString("k", moelua.Int(77)))
		if !s.SetUserValue(u, 1, tbl.Value()) || !s.SetUserValue(u, 3, u) {
			t.Fatal("SetUserValue failed on valid slots")
		}
		if v, ok := s.GetUserValue(u, 1); !ok || !s.RawEqual(v, tbl.Value()) {
			t.Fatalf("GetUserValue(u, 1) = (%v, %v)", v, ok)
		}
		if v, ok := s.GetUserValue(u, 2); !ok || !v.IsNil() {
			t.Fatalf("GetUserValue(u, 2) = (%v, %v), want (nil, true)", v, ok)
		}
		if v, ok := s.GetUserValue(u, 3); !ok || !s.RawEqual(v, u) {
			t.Fatalf("GetUserValue(u, 3) = (%v, %v)", v, ok)
		}

		l0, l1, lMax := moelua.LightUserdata(0), moelua.LightUserdata(0x1234), moelua.LightUserdata(^uint64(0))
		tok0, ok0 := l0.LightUDToken()
		tokMax, okMax := lMax.LightUDToken()
		if !l0.IsLightUD() || l0.IsUserdata() || !ok0 || tok0 != 0 || !okMax || tokMax != ^uint64(0) {
			t.Fatalf("LightUserdata token round-trip failed: (%d,%v) (%x,%v)", tok0, ok0, tokMax, okMax)
		}
		if _, ok := moelua.Int(0).LightUDToken(); ok {
			t.Fatal("Int(0).LightUDToken() should return false")
		}
		if _, ok := s.GetUserValue(l1, 1); ok || s.SetUserValue(l1, 1, moelua.Int(1)) {
			t.Fatal("LightUserdata must reject GetUserValue/SetUserValue")
		}

		mustOK(t, s.SetGlobal("L0", l0))
		mustOK(t, s.SetGlobal("L1", l1))
		mustOK(t, s.SetGlobal("L1B", moelua.LightUserdata(0x1234)))
		mustOK(t, s.SetGlobal("L2", moelua.LightUserdata(1)))
		res, err := s.DoString(`
			-- Go <-> Lua uservalue interop and PUC-Rio ldblib.c (int) index truncation.
			local v1, ok1 = debug.getuservalue(U, 1)
			assert(ok1 == true and v1.k == 77)
			assert(debug.setuservalue(U, 99, 4294967298) == U and debug.getuservalue(U, 2) == 99)
			assert(debug.setuservalue(U, 101, -4294967294) == U and debug.getuservalue(U, "4294967298") == 101)
			assert(debug.setuservalue(U, 12, 0x7fffffffffffffff) == nil and debug.getuservalue(L1) == nil)

			-- PUC-Rio ldblib.c:79-85 check order (#3 -> #1 -> #2), callee name, and method self diagnostics.
			local ok, msg = pcall(debug.setuservalue, U)
			assert(not ok and msg:find("bad argument #2 to 'debug.setuservalue' (value expected)", 1, true), msg)
			ok, msg = pcall(debug.setuservalue, "x", 1, "bad")
			assert(not ok and msg:find("bad argument #3 to 'debug.setuservalue'", 1, true), msg)
			ok, msg = pcall(debug.setuservalue, L1, {})
			assert(not ok and msg:find("bad argument #1 to 'debug.setuservalue' (userdata expected, got light userdata)", 1, true), msg)
			local box = { write = debug.setuservalue }
			ok, msg = pcall(function() box:write("data") end)
			assert(not ok and msg:find("calling 'write' on bad self (userdata expected, got table)", 1, true), msg)

			-- Non-zero light userdata tokens: identity, upvalueid isolation, weak table survival, shared type MT.
			local upv = 1
			local fn = function() return upv end
			local upid = debug.upvalueid(fn, 1)
			assert(rawequal(L1, L1B) and L1 == L1B and L1 ~= L0 and L2 ~= upid)
			assert(string.format("%p", L1) == "0x1234")
			local wk = setmetatable({ [L1] = L0 }, { __mode = "kv" })
			collectgarbage("collect")
			assert(wk[L1B] == L0)

			local lmt = { __name = "Tok", __eq = function() return true end, __index = { ping = function() return 42 end } }
			debug.setmetatable(L1, lmt)
			assert(tostring(L1) == "Tok: 0x1234" and L0.ping() == 42 and L0 ~= L1)
			return upid
		`)
		mustOK(t, err)
		if !res[0].IsLightUD() {
			t.Fatal("debug.upvalueid expected light userdata")
		}
		if _, ok := res[0].LightUDToken(); ok {
			t.Fatal("debug.upvalueid internal token must not decode via host LightUDToken")
		}
		if v, ok := s.GetUserValue(u, 2); !ok || v.Int() != 101 {
			t.Fatalf("GetUserValue(u, 2) = (%v, %v), want (101, true)", v, ok)
		}
		// Go TestUserdata[T] reads full host userdata payloads only (never light userdata).
		mt, _, err := s.NewMetatable("TokMT")
		mustOK(t, err)
		mustOK(t, s.SetMetatable(l1, mt))
		if _, ok, err := s.TestUserdata[any](l1, "TokMT"); err != nil || ok {
			t.Fatal("TestUserdata must return false for light userdata")
		}
	})

	// 2. Uservalue GC liveness with __gc finalizer across incremental/generational modes,
	// plus mid-allocation MemoryResource denial rollback (0 B leaked header).
	for _, tc := range []struct {
		name string
		mode moelua.GCMode
	}{{"incremental", moelua.GCIncremental}, {"generational", moelua.GCGenerational}} {
		t.Run("gc_"+tc.name, func(t *testing.T) {
			res := newTestMemResource("ud-uv", 0)
			s := mustNewState(t, moelua.WithLibs(moelua.LibBase), moelua.WithMemoryResource(res))
			defer func() {
				s.Close()
				res.assertClean(t)
			}()
			_, err := s.SetGCMode(tc.mode)
			mustOK(t, err)

			cur, err := s.NewUserdataUV("root", 1)
			mustOK(t, err)
			mustOK(t, s.SetGlobal("CHAIN", cur))
			leaf, err := s.NewTable(0, 1)
			mustOK(t, err)
			mustOK(t, leaf.SetString("x", moelua.Int(100)))
			if !s.SetUserValue(cur, 1, leaf.Value()) {
				t.Fatal("SetUserValue(leaf) failed")
			}

			var finSaw int64
			mt, err := s.NewTable(0, 1)
			mustOK(t, err)
			finFn, err := s.NewFunc1("ud_fin", func(st *moelua.State, args []moelua.Value) (moelua.Value, error) {
				if uv, ok := st.GetUserValue(args[0], 1); ok {
					if tb := st.TableOf(uv); tb != nil {
						finSaw = tb.GetString("x").Int()
					}
				}
				return moelua.Nil(), nil
			})
			mustOK(t, err)
			mustOK(t, mt.SetString("__gc", finFn))
			mustOK(t, s.SetMetatable(cur, mt))

			for range 4 {
				next, err := s.NewUserdataUV(nil, 1)
				mustOK(t, err)
				if !s.SetUserValue(next, 1, cur) {
					t.Fatal("SetUserValue(chain) failed")
				}
				mustOK(t, s.SetGlobal("CHAIN", next))
				cur = next
			}
			mustOK(t, s.CollectGarbage())
			mustOK(t, s.SetGlobal("CHAIN", moelua.Nil()))
			mustOK(t, s.CollectGarbage())
			if finSaw != 100 {
				t.Fatalf("finalizer observed %d, want 100", finSaw)
			}

			// Single mid-allocation MemoryResource denial retries & succeeds; double denial rolls back cleanly (0 B leaked).
			if tc.mode == moelua.GCIncremental {
				mustOK(t, s.CollectGarbage())
				mustOK(t, s.CollectGarbage())
				const slots = 8192
				res.failSizeOnce = slots * 16
				res.failSizeHits = 0
				uv, err := s.NewUserdataUV("retry-ok", slots)
				if err != nil || !s.SetUserValue(uv, slots, moelua.Int(88)) {
					t.Fatalf("1x deny NewUserdataUV retry failed: err=%v", err)
				}
				if got, ok := s.GetUserValue(uv, slots); !ok || got.Int() != 88 {
					t.Fatalf("1x deny last slot = (%v, %v), want (88, true)", got, ok)
				}
				mustOK(t, s.CollectGarbage())
				mustOK(t, s.CollectGarbage())
				before := s.MemoryStats()
				res.failSizeOnce = 0
				res.failAfter = res.attempts + 1
				if v, err := s.NewUserdataUV("deny-2x", slots); err == nil || !v.IsNil() {
					t.Fatalf("2x deny NewUserdataUV unexpectedly succeeded: v=%v err=%v", v, err)
				}
				after := s.MemoryStats()
				res.failAfter = 0
				if after.Live != before.Live || after.Metadata != before.Metadata || after.Reserved != 0 {
					t.Fatalf("2x deny leaked memory: live %d->%d meta %d->%d reserved=%d",
						before.Live, after.Live, before.Metadata, after.Metadata, after.Reserved)
				}
			}
		})
	}

	// 3. Template cloning isolates multi-uvalue userdata & light userdata across concurrent clones.
	t.Run("template_concurrent_clones", func(t *testing.T) {
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			u, err := s.NewUserdataUV("shared-immutable", 2)
			if err != nil {
				return err
			}
			if !s.SetUserValue(u, 1, moelua.Int(10)) || !s.SetUserValue(u, 2, moelua.LightUserdata(0xBEEF)) {
				return errors.New("template SetUserValue failed")
			}
			return s.SetGlobal("TUD", u)
		}, moelua.WithLibs(moelua.LibBase))
		mustOK(t, err)

		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		for id := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				cs, err := tmpl.NewState()
				if err != nil {
					errCh <- err
					return
				}
				defer cs.Close()
				u, err := cs.GetGlobal("TUD")
				if err != nil {
					errCh <- err
					return
				}
				if got, ok := cs.UserdataData[string](u); !ok || got != "shared-immutable" {
					errCh <- fmt.Errorf("clone %d payload = (%q, %v)", id, got, ok)
					return
				}
				v1, ok1 := cs.GetUserValue(u, 1)
				v2, ok2 := cs.GetUserValue(u, 2)
				if !ok1 || v1.Int() != 10 || !ok2 || v2 != moelua.LightUserdata(0xBEEF) {
					errCh <- fmt.Errorf("clone %d uv = (%v,%v) (%v,%v)", id, v1, ok1, v2, ok2)
					return
				}
				if !cs.SetUserValue(u, 1, moelua.Int(int64(100+id))) {
					errCh <- fmt.Errorf("clone %d SetUserValue failed", id)
					return
				}
				if v1, ok := cs.GetUserValue(u, 1); !ok || v1.Int() != int64(100+id) {
					errCh <- fmt.Errorf("clone %d mutated uv1 = (%v, %v)", id, v1, ok)
				}
			}(id)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

func TestTableNextAndForEach(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	res, err := s.DoString(`return { 10, 20, 30, a = "alpha", b = "beta" }`)
	if err != nil {
		t.Fatalf("DoString: %v", err)
	}
	tbl := s.TableOf(res[0])
	if tbl == nil {
		t.Fatalf("expected table")
	}

	seen := map[string]string{}
	if err := tbl.ForEach(func(k, v moelua.Value) error {
		seen[s.FormatValue(k)] = s.FormatValue(v)
		return nil
	}); err != nil {
		t.Fatalf("ForEach: %v", err)
	}
	want := map[string]string{"1": "10", "2": "20", "3": "30", "a": "alpha", "b": "beta"}
	if len(seen) != len(want) {
		t.Fatalf("ForEach count=%d want=%d: %v", len(seen), len(want), seen)
	}
	for k, w := range want {
		if seen[k] != w {
			t.Fatalf("ForEach[%q]=%q want %q", k, seen[k], w)
		}
	}

	// Early stop propagates caller error.
	sentinel := errors.New("stop-early")
	visits := 0
	err = tbl.ForEach(func(_, _ moelua.Value) error {
		visits++
		if visits == 2 {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) || visits != 2 {
		t.Fatalf("expected early stop sentinel at 2 visits, got err=%v visits=%d", err, visits)
	}

	// Invalid key to Next returns an error.
	missingKey, err := s.NewString("nonexistent-key")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := tbl.Next(missingKey); err == nil {
		t.Fatalf("expected invalid key error from Next")
	}

	// Unpinned table + GC keys/values stay live across GC and decoy slot reuse in ForEach.
	unpinned, _ := s.NewTable(0, 4)
	tagTbl := func(tag int64) moelua.Value {
		tb, _ := s.NewTable(0, 1)
		_ = tb.SetInt(1, moelua.Int(tag))
		return tb.Value()
	}
	wantKeyStr := strings.Repeat("k2_", 32)
	k2Str, _ := s.NewString(wantKeyStr)
	_ = unpinned.Set(tagTbl(101), tagTbl(201))
	_ = unpinned.Set(k2Str, tagTbl(202))
	gcSeen := map[int64]bool{}
	err = unpinned.ForEach(func(k, v moelua.Value) error {
		if err := unpinned.Set(k, moelua.Nil()); err != nil {
			return err
		}
		s.CollectGarbage()
		for range 16 {
			decoy, _ := s.NewTable(0, 4)
			_ = decoy.SetString("decoy", moelua.Int(999))
		}
		tag := s.TableOf(v).GetInt(1).Int()
		if kt := s.TableOf(k); kt != nil {
			if kt.GetInt(1).Int() != 101 || tag != 201 {
				t.Fatalf("table key/val corrupted across GC: tag=%d", tag)
			}
		} else if ks, ok := s.ToString(k); !ok || ks != wantKeyStr || tag != 202 {
			t.Fatalf("string key/val corrupted across GC: key=%q tag=%d", ks, tag)
		}
		gcSeen[tag] = true
		return nil
	})
	if err != nil || len(gcSeen) != 2 || !gcSeen[201] || !gcSeen[202] || s.Raw().PinTempMark() != 0 {
		t.Fatalf("ForEach GC protection failed: err=%v seen=%v depth=%d", err, gcSeen, s.Raw().PinTempMark())
	}
	s.CollectGarbage()
	if s.Raw().IsLive(unpinned.Value()) {
		t.Fatalf("unpinned table leaked after ForEach exited")
	}
	closeTbl, _ := s.NewTable(1, 0)
	_ = closeTbl.SetInt(1, moelua.Int(1))
	if got := closeTbl.ForEach(func(_, _ moelua.Value) error { s.Close(); return nil }); !errors.Is(got, moelua.ErrStateClosed) {
		t.Fatalf("ForEach after Close = %v, want ErrStateClosed", got)
	}
}

func TestPreloadModule(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	loads := 0
	if err := s.Preload("native.mathx", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		loads++
		mod, err := st.NewTable(0, 1)
		if err != nil {
			return nil, err
		}
		tripleFunc, err := st.NewFunc1("triple", func(_ *moelua.State, a []moelua.Value) (moelua.Value, error) {
			return moelua.Int(a[0].Int() * 3), nil
		})
		if err != nil {
			return nil, err
		}
		_ = mod.SetString("triple", tripleFunc)
		return []moelua.Value{mod.Value()}, nil
	}); err != nil {
		t.Fatalf("Preload: %v", err)
	}

	res, err := s.DoString(`
		local m1 = require("native.mathx")
		local m2 = require("native.mathx")
		return m1 == m2, m1.triple(14)
	`)
	if err != nil {
		t.Fatalf("DoString: %v", err)
	}
	if !res[0].IsTrue() || res[1].Int() != 42 || loads != 1 {
		t.Fatalf("unexpected preload behavior: res=%v loads=%d", res, loads)
	}
}

func TestGoDrivenCoroutines(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	res, err := s.DoString(`
		closed = false
		return function(init)
			local guard <close> = setmetatable({}, {
				__close = function() closed = true end
			})
			local a = coroutine.yield("step1", init + 1)
			local b = coroutine.yield("step2", a * 10)
			return "done", b + 5
		end
	`)
	if err != nil {
		t.Fatalf("DoString: %v", err)
	}
	th, err := s.NewThread(res[0])
	if err != nil {
		t.Fatalf("NewThread: %v", err)
	}
	if th.StatusString() != "suspended" || th.Status() != moelua.ThreadOK {
		t.Fatalf("fresh thread status=%v (%q)", th.Status(), th.StatusString())
	}
	if wrapped := s.ThreadOf(th.Value()); wrapped == nil || wrapped.Raw() != th.Raw() {
		t.Fatalf("ThreadOf roundtrip failed")
	}

	r1, yielded, err := th.Resume(moelua.Int(4))
	if err != nil || !yielded || len(r1) != 2 || s.FormatValue(r1[0]) != "step1" || r1[1].Int() != 5 {
		t.Fatalf("Resume 1: res=%v yielded=%v err=%v", r1, yielded, err)
	}
	if th.Status() != moelua.ThreadSuspended || th.StatusString() != "suspended" {
		t.Fatalf("after yield status=%v (%q)", th.Status(), th.StatusString())
	}

	r2, yielded, err := th.Resume(moelua.Int(7))
	if err != nil || !yielded || len(r2) != 2 || s.FormatValue(r2[0]) != "step2" || r2[1].Int() != 70 {
		t.Fatalf("Resume 2: res=%v yielded=%v err=%v", r2, yielded, err)
	}

	r3, yielded, err := th.Resume(moelua.Int(100))
	if err != nil || yielded || len(r3) != 2 || s.FormatValue(r3[0]) != "done" || r3[1].Int() != 105 {
		t.Fatalf("Resume 3: res=%v yielded=%v err=%v", r3, yielded, err)
	}
	if th.Status() != moelua.ThreadDead || th.StatusString() != "dead" {
		t.Fatalf("after return status=%v (%q)", th.Status(), th.StatusString())
	}
	closed, err := s.GetGlobal("closed")
	if err != nil {
		t.Fatal(err)
	}
	if !closed.IsTrue() {
		t.Fatalf("expected <close> variable to run on coroutine completion")
	}

	// Test Close() running <close> metamethod on a suspended coroutine.
	res2, err := s.DoString(`
		aborted_closed = false
		return function()
			local guard <close> = setmetatable({}, {
				__close = function() aborted_closed = true end
			})
			coroutine.yield("waiting")
		end
	`)
	if err != nil {
		t.Fatalf("DoString 2: %v", err)
	}
	th2, err := s.NewThread(res2[0])
	if err != nil {
		t.Fatalf("NewThread 2: %v", err)
	}
	if _, y, err := th2.Resume(); err != nil || !y {
		t.Fatalf("Resume th2: yielded=%v err=%v", y, err)
	}
	if err := th2.Close(); err != nil {
		t.Fatalf("th2.Close: %v", err)
	}
	abortedClosed, err := s.GetGlobal("aborted_closed")
	if err != nil {
		t.Fatal(err)
	}
	if th2.Status() != moelua.ThreadDead || !abortedClosed.IsTrue() {
		t.Fatalf("expected th2 dead and <close> executed; status=%v closed=%v", th2.Status(), abortedClosed)
	}
}

func TestDynamicGoFuncsCollectableInWeakTables(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	if err := s.RegisterFunc("make_fn", func(s *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		dynamicFunc, err := s.NewFunc("dyn", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			return []moelua.Value{moelua.Int(1)}, nil
		})
		if err != nil {
			return nil, err
		}
		return []moelua.Value{
			dynamicFunc,
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFunc("make_fn1", func(s *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		dynamicFastFunc, err := s.NewFunc1("dyn1", func(_ *moelua.State, _ []moelua.Value) (moelua.Value, error) {
			return moelua.Int(2), nil
		})
		if err != nil {
			return nil, err
		}
		return []moelua.Value{
			dynamicFastFunc,
		}, nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.DoString(`
		local w = setmetatable({}, {__mode = "v"})
		w.f = make_fn()
		w.f1 = make_fn1()
		assert(w.f() == 1 and w.f1() == 2)
		collectgarbage("collect")
		assert(w.f == nil, "NewFunc callback should be collected from weak-value table")
		assert(w.f1 == nil, "NewFunc1 callback should be collected from weak-value table")
	`); err != nil {
		t.Fatalf("weak table collection test failed: %v", err)
	}
}

func TestGoClosureUpvalues(t *testing.T) {
	// 1. Upvalue binding, 255/256 bounds, Lua debug bidirectional interop, rooted nested callbacks,
	// host hook isolation, and Go message-handler isolation.
	t.Run("api_interop_and_isolation", func(t *testing.T) {
		s := mustNewState(t)
		defer s.Close()

		var nilState *moelua.State
		if v, ok := s.Upvalue(1); ok || !v.IsNil() || s.SetUpvalue(1, moelua.Int(1)) || nilState.SetUpvalue(1, moelua.Int(1)) {
			t.Fatal("Upvalue/SetUpvalue outside callback or on nil State must return false")
		}

		// Bounds: 256 upvalues rejected, 255 accepted (lfunc.h:29 / lapi.c:619 MAXUPVAL = 255).
		var tooMany [256]moelua.Value
		if _, err := s.NewFunc("too_many", func(*moelua.State, []moelua.Value) ([]moelua.Value, error) { return nil, nil }, tooMany[:]...); err == nil {
			t.Fatal("NewFunc with 256 upvalues must fail")
		}
		var maxUV [255]moelua.Value
		maxUV[254] = moelua.Int(255)
		maxFn, err := s.NewFunc1("max_uv", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
			v, ok := cur.Upvalue(255)
			if !ok || cur.SetUpvalue(256, moelua.Int(1)) {
				return moelua.Nil(), errors.New("slot 255 missing or 256 accepted")
			}
			if _, ok := cur.Upvalue(0); ok {
				return moelua.Nil(), errors.New("slot 0 accepted")
			}
			return v, nil
		}, maxUV[:]...)
		mustOK(t, err)
		if got, err := s.Call1(maxFn); err != nil || got.Int() != 255 {
			t.Fatalf("Call1(maxFn) = (%v, %v), want (255, nil)", got, err)
		}

		// Multi-upvalue NewFunc & NewFunc1, valid nil slot, rooted nested callback & Lua debug interop.
		mustOK(t, s.RegisterFunc1("probe", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
			v, _ := cur.Upvalue(1)
			return v, nil
		}, moelua.Int(700)))
		mustOK(t, s.RegisterFunc("outer", func(cur *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			u1, ok1 := cur.Upvalue(1)
			u2, ok2 := cur.Upvalue(2)
			if !ok1 || !ok2 {
				return nil, errors.New("outer upvalues missing")
			}
			probe, err := cur.GetGlobal("probe")
			if err != nil {
				return nil, err
			}
			inVal, err := cur.Call1(probe)
			if err != nil {
				return nil, err
			}
			if len(args) > 0 && !cur.SetUpvalue(2, args[0]) {
				return nil, errors.New("SetUpvalue(2) failed")
			}
			return []moelua.Value{u1, u2, inVal}, nil
		}, moelua.Int(10), moelua.Nil()))
		mustOK(t, s.RegisterFunc1("bump", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
			v, _ := cur.Upvalue(1)
			next := moelua.Int(v.Int() + 1)
			cur.SetUpvalue(1, next)
			return next, nil
		}, moelua.Int(0)))

		mustOK(t, s.CollectGarbage())
		_, err = s.DoString(`
			assert(debug.getinfo(outer, "u").nups == 2 and debug.getinfo(bump, "u").nups == 1)
			local _, v1 = debug.getupvalue(outer, 1)
			local _, v2 = debug.getupvalue(outer, 2)
			assert(v1 == 10 and v2 == nil)
			local a, b, c = outer("set")
			assert(a == 10 and b == nil and c == 700)
			assert(debug.setupvalue(outer, 1, 20) == "")
			local a2, b2 = outer()
			assert(a2 == 20 and b2 == "set" and bump() == 1 and bump() == 2)
		`)
		mustOK(t, err)

		// Host hook cannot access hooked frame's upvalues, while nested Call1 of rooted probe accesses its own.
		var hookSawUV bool
		var hookNested int64
		mustOK(t, s.SetHostHook(func(hs *moelua.State, _ moelua.HookEvent, _ int) error {
			if _, ok := hs.Upvalue(1); ok {
				hookSawUV = true
			}
			if hookNested == 0 {
				if probe, err := hs.GetGlobal("probe"); err == nil {
					if v, err := hs.Call1(probe); err == nil {
						hookNested = v.Int()
					}
				}
			}
			return nil
		}, moelua.HookMaskCall, 0))
		mustOK(t, s.CollectGarbage())
		_, err = s.DoString(`bump()`)
		mustOK(t, err)
		mustOK(t, s.SetHostHook(nil, 0, 0))
		if hookSawUV || hookNested != 700 {
			t.Fatalf("hook isolation: sawUV=%v nested=%d", hookSawUV, hookNested)
		}

		// Go message handler cannot read errored callback's upvalues.
		failFn, err := s.NewFunc1("fail_uv", func(*moelua.State, []moelua.Value) (moelua.Value, error) {
			return moelua.Nil(), errors.New("boom")
		}, moelua.Int(123))
		mustOK(t, err)
		msgSawUV := false
		_, err = s.CallProtected1WithHandler(failFn, func(ms *moelua.State, errVal moelua.Value) (moelua.Value, error) {
			if _, ok := ms.Upvalue(1); ok {
				msgSawUV = true
			}
			return errVal, nil
		})
		if err == nil || msgSawUV {
			t.Fatalf("msg handler isolation: err=%v msgSawUV=%v", err, msgSawUV)
		}
	})

	// 2. GC liveness/reclamation (incremental & generational, __gc finalizer with upvalue),
	// MemoryResource header-page & upval-slice denial rollback (0 B Live/Metadata/Reserved leak),
	// emergency-GC root preservation on retry, and 0-alloc fast paths.
	t.Run("gc_rollback_and_fastpath", func(t *testing.T) {
		for _, mode := range []moelua.GCMode{moelua.GCIncremental, moelua.GCGenerational} {
			res := newTestMemResource("upval-gc", 0)
			s := mustNewState(t, moelua.WithLibs(moelua.LibBase), moelua.WithMemoryResource(res))
			_, err := s.SetGCMode(mode)
			mustOK(t, err)

			released := 0
			ext, err := s.NewExternalString([]byte("upval-ext-payload"), func([]byte) { released++ })
			mustOK(t, err)
			mustOK(t, s.RegisterFunc1("read_box", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
				uv, _ := cur.Upvalue(1)
				return uv, nil
			}, ext))

			var finSaw int64
			mt, _, err := s.NewMetatable("uv_fin_mt")
			mustOK(t, err)
			finFn, err := s.NewFunc1("uv_fin", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
				if v, ok := cur.Upvalue(1); ok {
					finSaw = v.Int()
				}
				return moelua.Nil(), nil
			}, moelua.Int(55))
			mustOK(t, err)
			mustOK(t, mt.SetString("__gc", finFn))
			ud, err := s.NewUserdataWithMeta(nil, mt)
			mustOK(t, err)
			mustOK(t, s.SetGlobal("FIN_UD", ud))

			mustOK(t, s.CollectGarbage())
			mustOK(t, s.CollectGarbage())
			if released != 0 {
				t.Fatalf("mode %v: external string upvalue prematurely released", mode)
			}
			got, err := s.DoString(`return read_box()`)
			mustOK(t, err)
			if s.FormatValue(got[0]) != "upval-ext-payload" {
				t.Fatalf("mode %v: read_box() = %q", mode, s.FormatValue(got[0]))
			}
			mustOK(t, s.SetGlobal("read_box", moelua.Nil()))
			mustOK(t, s.SetGlobal("FIN_UD", moelua.Nil()))
			mustOK(t, s.CollectGarbage())
			mustOK(t, s.CollectGarbage())
			if released != 1 || finSaw != 55 {
				t.Fatalf("mode %v: released=%d finSaw=%d, want 1 and 55", mode, released, finSaw)
			}

			// 1x deny on 4096 B upval slice triggers emergency GC keeping unpinned uvs[0] alive on retry.
			if mode == moelua.GCIncremental {
				var uvs [255]moelua.Value
				anchor, err := s.NewTable(0, 1)
				mustOK(t, err)
				mustOK(t, anchor.SetString("k", moelua.Int(77)))
				uvs[0] = anchor.Value()
				res.failSizeOnce = 4096
				res.failSizeHits = 0
				okFn, err := s.NewFunc1("retry1", func(cur *moelua.State, _ []moelua.Value) (moelua.Value, error) {
					v, _ := cur.Upvalue(1)
					return cur.TableOf(v).GetString("k"), nil
				}, uvs[:]...)
				res.failSizeOnce = 0
				mustOK(t, err)
				if res.failSizeHits != 2 {
					t.Fatalf("1x deny expected 2 hits (1 deny + 1 retry), got %d", res.failSizeHits)
				}
				if v, err := s.Call1(okFn); err != nil || v.Int() != 77 {
					t.Fatalf("1x deny retry Call1 = (%v, %v), want (77, nil)", v, err)
				}
			}
			s.Close()
			res.assertClean(t)

			// Mid-allocation denial on 2048 B header page (allowing 4096 B upval slice) must roll
			// back with zero Live/Metadata/Reserved leak (including zero GoRefs growth).
			hRes := newTestMemResource("upval-hdr-deny", 0)
			hs := mustNewState(t, moelua.WithLibs(moelua.LibNone), moelua.WithMemoryResource(hRes))
			_, err = hs.SetGCMode(mode)
			mustOK(t, err)
			pre, err := hs.NewTable(0, 0)
			mustOK(t, err)
			mustOK(t, hs.SetGlobal("PRE", pre.Value()))
			mustOK(t, hs.CollectGarbage())
			mustOK(t, hs.CollectGarbage())
			before := hs.MemoryStats()
			var uvs [255]moelua.Value
			hRes.failAfter = hRes.attempts + 2 // allow first 4096 B slice, deny 2048 B header page and retry
			startAttempts := hRes.attempts
			if v, err := hs.NewFunc1("deny_hdr", func(*moelua.State, []moelua.Value) (moelua.Value, error) { return moelua.Nil(), nil }, uvs[:]...); err == nil || !v.IsNil() {
				t.Fatalf("mode %v: header-page deny NewFunc1 succeeded: v=%v err=%v", mode, v, err)
			}
			hRes.failAfter = 0
			mustOK(t, hs.CollectGarbage())
			mustOK(t, hs.CollectGarbage())
			after := hs.MemoryStats()
			if hRes.attempts-startAttempts < 3 || after.Live != before.Live || after.Metadata != before.Metadata || after.Reserved != 0 {
				t.Fatalf("mode %v: header deny leaked: attempts=%d live %d->%d meta %d->%d reserved=%d",
					mode, hRes.attempts-startAttempts, before.Live, after.Live, before.Metadata, after.Metadata, after.Reserved)
			}
			hs.SetMemoryLimit(before.Used() + 256)
			if _, err := hs.NewTable(0, 0); err != nil {
				t.Fatalf("mode %v: NewTable under before+256B failed after rollback: %v", mode, err)
			}
			hs.SetMemoryLimit(0)
			hs.Close()
			hRes.assertClean(t)
		}

		// Zero-alloc single-return fast path for NewFunc1 with upvalues: Call1, OP_CALL, and OP_TAILCALL.
		s := mustNewState(t, moelua.WithLibs(moelua.LibNone))
		defer s.Close()
		mustOK(t, s.RegisterFunc1("fast_uv", func(cur *moelua.State, args []moelua.Value) (moelua.Value, error) {
			v, _ := cur.Upvalue(1)
			next := moelua.Int(v.Int() + args[0].Int())
			cur.SetUpvalue(1, next)
			return next, nil
		}, moelua.Int(0)))
		_, err := s.DoString(`
			tail_fn = function(x) return fast_uv(x) end
			call_fn = function(x) local r = fast_uv(x); return r end
		`)
		mustOK(t, err)
		for _, name := range []string{"fast_uv", "tail_fn", "call_fn"} {
			fn, err := s.GetGlobal(name)
			mustOK(t, err)
			if allocs := testing.AllocsPerRun(100, func() {
				if _, err := s.Call1(fn, moelua.Int(1)); err != nil {
					t.Fatal(err)
				}
			}); allocs != 0 {
				t.Fatalf("%s(NewFunc1+upvalue) allocs/op = %v, want 0", name, allocs)
			}
		}
	})

	// 3. Template cloning isolates Go closure Lua upvalues (table, string, int) across concurrent clones.
	t.Run("template_concurrent_clones", func(t *testing.T) {
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			vals, err := s.DoString(`return {base = 10}, 0, "clone-tag"`)
			if err != nil {
				return err
			}
			return s.RegisterFunc1("step", func(cur *moelua.State, args []moelua.Value) (moelua.Value, error) {
				cVal, _ := cur.Upvalue(1)
				nVal, _ := cur.Upvalue(2)
				sVal, _ := cur.Upvalue(3)
				if cur.FormatValue(sVal) != "clone-tag" {
					return moelua.Nil(), errors.New("corrupted string upvalue")
				}
				next := moelua.Int(nVal.Int() + args[0].Int())
				cur.SetUpvalue(2, next)
				return moelua.Int(cur.TableOf(cVal).GetString("base").Int() + next.Int()), nil
			}, vals...)
		}, moelua.WithLibs(moelua.LibNone))
		mustOK(t, err)

		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		for id := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				cs, err := tmpl.NewState()
				if err != nil {
					errCh <- err
					return
				}
				defer cs.Close()
				fn, err := cs.GetGlobal("step")
				if err != nil {
					errCh <- err
					return
				}
				v1, err1 := cs.Call1(fn, moelua.Int(int64(id+1)))
				v2, err2 := cs.Call1(fn, moelua.Int(int64(id+1)))
				if err1 != nil || err2 != nil || v1.Int() != int64(10+id+1) || v2.Int() != int64(10+2*(id+1)) {
					errCh <- fmt.Errorf("clone %d got (%v,%v) (%v,%v)", id, v1, err1, v2, err2)
				}
			}(id)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

func TestStreamingPublicAPI(t *testing.T) {
	// 1. CompileReader + Chunk.DumpTo + LoadChunkReader round-trip (memory stream does not strip BOM/#).
	fileSrc := "\xef\xbb\xbf#!/usr/bin/env lua\nreturn debug.getinfo(1).currentline, 6 * 7\n"
	memSrc := "return 6 * 7\n"
	if _, err := moelua.CompileReader("@stream_api.lua", strings.NewReader(fileSrc)); err == nil {
		t.Fatalf("expected CompileReader on memory stream to reject BOM/shebang")
	}
	ch, err := moelua.CompileReader("@stream_api.lua", strings.NewReader(memSrc))
	if err != nil {
		t.Fatalf("CompileReader failed: %v", err)
	}
	var binBuf bytes.Buffer
	if err := ch.DumpTo(&binBuf, false); err != nil {
		t.Fatalf("Chunk.DumpTo failed: %v", err)
	}
	ch2, err := moelua.LoadChunkReader(bytes.NewReader(binBuf.Bytes()))
	if err != nil {
		t.Fatalf("LoadChunkReader failed: %v", err)
	}

	s := mustNewState(t)
	defer s.Close()
	fn, err := s.Load(ch2)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	res, err := s.Call(fn)
	if err != nil || len(res) != 1 || res[0].Int() != 42 {
		t.Fatalf("unexpected Call result: res=%v err=%v", res, err)
	}

	// 2. State.DoReader streams both text and binary chunks (including large comments under a tight memLimit).
	sMem := mustNewState(t, moelua.WithMemoryLimit(131072))
	defer sMem.Close()
	bigSrc := strings.Repeat("-- "+strings.Repeat("x", 1020)+"\n", 512) + "return 9876\n"
	resMem, err := sMem.DoReader("=big_stream_api", strings.NewReader(bigSrc))
	if err != nil || len(resMem) != 1 || resMem[0].Int() != 9876 {
		t.Fatalf("DoReader large source under 128KiB memLimit failed: res=%v err=%v", resMem, err)
	}

	// 3. State.DoFile streams text (stripping BOM + single '#' line while preserving line 2) and binary files.
	dir := t.TempDir()
	textPath := filepath.Join(dir, "script.lua")
	if err := os.WriteFile(textPath, []byte(fileSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	resText, err := s.DoFile(textPath)
	if err != nil || len(resText) != 2 || resText[0].Int() != 2 || resText[1].Int() != 42 {
		t.Fatalf("DoFile(text) failed: res=%v err=%v", resText, err)
	}
	if err := os.WriteFile(textPath, []byte("#1\n#2\nreturn 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadFile(textPath); err == nil || !strings.Contains(err.Error(), ":2:") {
		t.Fatalf("LoadFile(two '#' lines) expected line-2 error, got %v", err)
	}
	binPath := filepath.Join(dir, "script.luac")
	if err := os.WriteFile(binPath, binBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	resBin, err := s.DoFile(binPath)
	if err != nil || len(resBin) != 1 || resBin[0].Int() != 42 {
		t.Fatalf("DoFile(binary) failed: res=%v err=%v", resBin, err)
	}
	if err := os.WriteFile(binPath, append([]byte("\xef\xbb\xbf#!\r\n"), binBuf.Bytes()...), 0o600); err != nil {
		t.Fatal(err)
	}
	resBinHdr, err := s.DoFile(binPath, moelua.WithLoadMode("b"))
	if err != nil || len(resBinHdr) != 1 || resBinHdr[0].Int() != 42 {
		t.Fatalf("DoFile(BOM+shebang+binary) failed: res=%v err=%v", resBinHdr, err)
	}
}

func TestStateCompileChecksStateAndMemoryLimit(t *testing.T) {
	// 1. Closed / nil State returns ErrStateClosed from Compile and CompileReader.
	var nilState *moelua.State
	if _, err := nilState.Compile("=nil", "return 1"); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on nil State.Compile, got %v", err)
	}
	if _, err := nilState.CompileReader("=nil", strings.NewReader("return 1")); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on nil State.CompileReader, got %v", err)
	}
	closed := mustNewState(t)
	closed.Close()
	if _, err := closed.Compile("=closed", "return 1"); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.Compile, got %v", err)
	}
	if _, err := closed.CompileReader("=closed", strings.NewReader("return 1")); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("expected ErrStateClosed on closed State.CompileReader, got %v", err)
	}

	// 2. State.Compile, State.CompileReader, and State.DoString enforce WithMemoryLimit.
	hugeLit := `return "` + strings.Repeat("a", 512*1024) + `"`
	sMem := mustNewState(t, moelua.WithMemoryLimit(128*1024))
	defer sMem.Close()
	if _, err := sMem.Compile("=big", hugeLit); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("expected memory error from State.Compile, got %v", err)
	}
	if _, err := sMem.CompileReader("=big", strings.NewReader(hugeLit)); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("expected memory error from State.CompileReader, got %v", err)
	}
	if _, err := sMem.DoString(hugeLit); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("expected memory error from State.DoString, got %v", err)
	}

	// 3. Standalone and State compile/load APIs share unified C stack overflow semantics
	//    (bare "C stack overflow", ErrCStackOverflow, not *SyntaxError) and live nCcalls budget.
	codeN := func(n int) string { return "return " + strings.Repeat("(", n) + "1" + strings.Repeat(")", n) }
	sRec := mustNewState(t)
	for _, tc := range []struct {
		name string
		fn   func(string) error
	}{
		{"moelua.Compile", func(src string) error { _, e := moelua.Compile("=p", src); return e }},
		{"moelua.CompileReader", func(src string) error { _, e := moelua.CompileReader("=p", strings.NewReader(src)); return e }},
		{"State.Compile", func(src string) error { _, e := sRec.Compile("=p", src); return e }},
		{"State.CompileReader", func(src string) error { _, e := sRec.CompileReader("=p", strings.NewReader(src)); return e }},
	} {
		if err := tc.fn(codeN(197)); err != nil {
			t.Fatalf("%s(197) failed: %v", tc.name, err)
		}
		err := tc.fn(codeN(198))
		var se *compiler.SyntaxError
		if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorRuntime || err.Error() != "C stack overflow" || !errors.Is(err, compiler.ErrCStackOverflow) || errors.As(err, &se) {
			t.Fatalf("%s(198) = (%T, kind=%v/%v) %v, want bare ErrCStackOverflow (ErrorRuntime)", tc.name, err, kind, ok, err)
		}
	}

	cb, err := sRec.NewFunc("compile_nested", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
		src := codeN(int(args[0].Int()))
		_, e1 := st.Compile("=nested_str", src)
		_, e2 := st.CompileReader("=nested_rdr", strings.NewReader(src))
		_, e3 := st.LoadReader("=nested_load", strings.NewReader(src))
		fmtErr := func(e error) moelua.Value {
			if e == nil {
				return moelua.Nil()
			}
			v, _ := st.NewString(e.Error())
			return v
		}
		return []moelua.Value{fmtErr(e1), fmtErr(e2), fmtErr(e3)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sRec.SetGlobal("compile_nested", cb)
	if _, err := sRec.DoString(`
		local ok1, e1, e2, e3 = pcall(compile_nested, 195)
		assert(ok1 and e1 == nil and e2 == nil and e3 == nil, tostring(e1) .. " " .. tostring(e2) .. " " .. tostring(e3))
		local ok2, f1, f2, f3 = pcall(compile_nested, 196)
		assert(ok2 and f1 == "C stack overflow" and f2 == "C stack overflow" and f3 == "C stack overflow",
			tostring(f1) .. " | " .. tostring(f2) .. " | " .. tostring(f3))
		local ok3, r1, r2, r3 = pcall(compile_nested, 195)
		assert(ok3 and r1 == nil and r2 == nil and r3 == nil, "budget not restored after overflow")
	`); err != nil {
		t.Fatalf("root unified nCcalls check failed: %v", err)
	}
	// Top-level Compile C stack overflow error message must stay valid after State.Close.
	_, ovfErr := sRec.Compile("=top_ovf", codeN(200))
	sRec.Close()
	if ovfErr == nil || ovfErr.Error() != "C stack overflow" {
		t.Fatalf("expected materialized C stack overflow after Close, got %v", ovfErr)
	}
}

func TestCall1AndToStringClonesAcrossClose(t *testing.T) {
	s := mustNewState(t)
	res, err := s.DoString(`return function(a, b) return "sum=" .. tostring(a + b) end`)
	if err != nil || len(res) != 1 {
		t.Fatalf("DoString failed: %v %v", res, err)
	}
	v, err := s.Call1(res[0], moelua.Int(19), moelua.Int(23))
	if err != nil {
		t.Fatalf("Call1 failed: %v", err)
	}
	got, ok := s.ToString(v)
	if !ok || got != "sum=42" {
		t.Fatalf("ToString = (%q, %v), want (\"sum=42\", true)", got, ok)
	}
	if _, ok := s.ToString(moelua.Int(7)); ok {
		t.Fatalf("ToString on non-string must return false")
	}
	// Close the State and overwrite Go heap; the cloned Go string must stay intact.
	s.Close()
	if got != "sum=42" {
		t.Fatalf("cloned string corrupted after Close: %q", got)
	}
	if _, err := s.Call1(res[0]); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatalf("Call1 on closed State = %v, want ErrStateClosed", err)
	}
}

func TestStateFormatValueRawEqualAndLuaErrorStability(t *testing.T) {
	s := mustNewState(t)
	if got := s.FormatValue(moelua.Int(123)); got != "123" {
		t.Fatalf("FormatValue(123) = %q", got)
	}
	strVal, err := s.NewString("arena_boundary_msg_1")
	if err != nil {
		t.Fatal(err)
	}
	gotStr := s.FormatValue(strVal)
	if gotStr != "arena_boundary_msg_1" {
		t.Fatalf("FormatValue(str) = %q", gotStr)
	}
	if !s.RawEqual(moelua.Int(7), moelua.Float(7.0)) || s.RawEqual(moelua.Int(7), moelua.Int(8)) {
		t.Fatalf("RawEqual numeric mismatch")
	}
	helloA, err := s.NewString("hello")
	if err != nil {
		t.Fatal(err)
	}
	helloB, err := s.NewString("hello")
	if err != nil {
		t.Fatal(err)
	}
	helloC, err := s.NewString("hello")
	if err != nil {
		t.Fatal(err)
	}
	world, err := s.NewString("world")
	if err != nil {
		t.Fatal(err)
	}
	if !s.RawEqual(helloA, helloB) || s.RawEqual(helloC, world) {
		t.Fatalf("RawEqual string mismatch")
	}

	// Uncaught LuaError returned from DoString/Call/Call1/Resume must retain a stable Error()
	// string even after GC sweeps and overwrites the original Arena slot AND after State.Close().
	_, callErr := s.DoString(`error(string.sub("ZZerr_payload_call_0001", 3), 0)`)
	if callErr == nil {
		t.Fatal("expected error from DoString")
	}
	fnRes, err := s.DoString(`return function() error(string.sub("YYerr_payload_call1_002", 3), 0) end`)
	if err != nil || len(fnRes) != 1 {
		t.Fatalf("setup Call1 error fn failed: %v %v", fnRes, err)
	}
	_, call1Err := s.Call1(fnRes[0])
	if call1Err == nil {
		t.Fatal("expected error from Call1")
	}
	coFnRes, err := s.DoString(`return function() error(string.sub("XXerr_payload_coro_0003", 3), 0) end`)
	if err != nil || len(coFnRes) != 1 {
		t.Fatalf("setup coro error fn failed: %v %v", coFnRes, err)
	}
	co, err := s.NewThread(coFnRes[0])
	if err != nil {
		t.Fatal(err)
	}
	_, _, coroErr := co.Resume()
	if coroErr == nil {
		t.Fatal("expected error from Resume")
	}

	// Sweep unreachable Arena error strings and overwrite slots with fresh 21-byte strings.
	s.CollectGarbage()
	for i := range 64 {
		replacement, err := s.NewString(fmt.Sprintf("overwrite_slot_x_%04d", i))
		if err != nil {
			t.Fatal(err)
		}
		_ = replacement
	}
	if callErr.Error() != "err_payload_call_0001" {
		t.Fatalf("DoString LuaError corrupted after GC reuse: %q", callErr.Error())
	}
	if call1Err.Error() != "err_payload_call1_002" {
		t.Fatalf("Call1 LuaError corrupted after GC reuse: %q", call1Err.Error())
	}
	if coroErr.Error() != "err_payload_coro_0003" {
		t.Fatalf("Resume LuaError corrupted after GC reuse: %q", coroErr.Error())
	}

	s.Close()
	if gotStr != "arena_boundary_msg_1" {
		t.Fatalf("FormatValue string corrupted after Close: %q", gotStr)
	}
	if callErr.Error() != "err_payload_call_0001" || call1Err.Error() != "err_payload_call1_002" || coroErr.Error() != "err_payload_coro_0003" {
		t.Fatalf("LuaError messages corrupted after Close: %q / %q / %q", callErr.Error(), call1Err.Error(), coroErr.Error())
	}
}

func TestDeleteLongStringKeyViaLookupString(t *testing.T) {
	s := mustNewState(t)
	defer s.Close()

	longKey := strings.Repeat("k", 64)
	missingKey := strings.Repeat("m", 64)

	tbl, err := s.NewTable(0, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.SetString(longKey, moelua.Int(123)); err != nil {
		t.Fatalf("SetString insert: %v", err)
	}
	if got := tbl.GetString(longKey); !got.IsInt() || got.Int() != 123 {
		t.Fatalf("GetString before delete = %v, want 123", got)
	}
	// Delete existing >40-byte key through LookupString transient probe.
	if err := tbl.SetString(longKey, moelua.Nil()); err != nil {
		t.Fatalf("SetString delete: %v", err)
	}
	if got := tbl.GetString(longKey); !got.IsNil() {
		t.Fatalf("GetString after delete = %v, want nil", got)
	}
	// Deleting an absent >40-byte key must be a clean no-op.
	if err := tbl.SetString(missingKey, moelua.Nil()); err != nil {
		t.Fatalf("SetString delete missing: %v", err)
	}

	// Same path through SetGlobal and Preload.
	if err := s.SetGlobal(longKey, moelua.Int(456)); err != nil {
		t.Fatalf("SetGlobal insert: %v", err)
	}
	if got, err := s.GetGlobal(longKey); err != nil || !got.IsInt() || got.Int() != 456 {
		t.Fatalf("GetGlobal before delete = (%v, %v), want (456, nil)", got, err)
	}
	if err := s.SetGlobal(longKey, moelua.Nil()); err != nil {
		t.Fatalf("SetGlobal delete: %v", err)
	}
	if got, err := s.GetGlobal(longKey); err != nil || !got.IsNil() {
		t.Fatalf("GetGlobal after delete = (%v, %v), want (nil, nil)", got, err)
	}
	if err := s.Preload(longKey, func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return []moelua.Value{moelua.Bool(true)}, nil
	}); err != nil {
		t.Fatalf("Preload insert: %v", err)
	}
	if err := s.Preload(longKey, nil); err != nil {
		t.Fatalf("Preload delete: %v", err)
	}
}

func TestChunkBorrowedVsDoStringOwned(t *testing.T) {
	payload := strings.Repeat("Q", 64*1024)
	src := `return function() return "` + payload + `" end`
	ch, err := moelua.Compile("=shared", src)
	if err != nil {
		t.Fatal(err)
	}
	s := mustNewState(t)
	defer s.Close()
	s.CollectGarbage()
	base := s.MemoryUsage()

	loadFn, err := s.Load(ch)
	if err != nil {
		t.Fatal(err)
	}
	fn1, err := s.Call1(loadFn)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := s.Pin(fn1)
	if err != nil {
		t.Fatal(err)
	}
	borrowedDelta := s.MemoryUsage() - base
	p1.Release()
	s.CollectGarbage()

	res2, err := s.DoString(src)
	if err != nil || len(res2) != 1 {
		t.Fatalf("DoString: (%v, %v)", res2, err)
	}
	p2, err := s.Pin(res2[0])
	if err != nil {
		t.Fatal(err)
	}
	if ownedDelta := s.MemoryUsage() - base; ownedDelta <= borrowedDelta+int64(len(payload))/2 {
		t.Fatalf("owned delta (%d) did not exceed borrowed delta (%d)", ownedDelta, borrowedDelta)
	}
	p2.Release()
	s.CollectGarbage()
	if st := s.MemoryStats(); st.Temporary != 0 || st.Reserved != 0 {
		t.Fatalf("residual stats: %+v", st)
	}
}

func TestMetamethodValueOps(t *testing.T) {
	t.Run("IndexingAndReceiverSurvival", func(t *testing.T) {
		s := mustNewState(t)
		defer s.Close()

		if _, err := s.DoString(`
			writes = {}
			backing = { x = 10, [1] = "one" }
			proxy = setmetatable({ own = 7 }, {
				__index = setmetatable({}, { __index = backing }),
				__newindex = function(t, k, v)
					writes[#writes + 1] = tostring(k) .. "=" .. tostring(v)
				end,
			})
			c2000 = { v = 77 }
			for i = 1, 2000 do c2000 = setmetatable({}, { __index = c2000 }) end
			c2000m = {}
			for i = 1, 2000 do c2000m = setmetatable({}, { __index = c2000m }) end
		`); err != nil {
			t.Fatal(err)
		}

		proxy, _ := s.GetGlobal("proxy")
		if v, err := s.GetField(proxy, "x"); err != nil || v.Int() != 10 {
			t.Fatalf("GetField chain: (%v, %v)", v, err)
		}
		if v, err := s.GetIndex(proxy, 1); err != nil || s.FormatValue(v) != "one" {
			t.Fatalf("GetIndex chain: (%v, %v)", v, err)
		}
		if err := s.SetField(proxy, "own", moelua.Int(8)); err != nil {
			t.Fatalf("SetField existing: %v", err)
		}
		if err := s.SetField(proxy, "missing", moelua.Int(9)); err != nil {
			t.Fatalf("SetField __newindex: %v", err)
		}
		if err := s.SetIndex(proxy, 2, moelua.Int(20)); err != nil {
			t.Fatalf("SetIndex __newindex: %v", err)
		}
		if err := s.SetTable(proxy, moelua.Nil(), moelua.Int(30)); err != nil {
			t.Fatalf("SetTable nil key with __newindex: %v", err)
		}
		if err := s.SetTable(proxy, moelua.Float(math.NaN()), moelua.Int(40)); err != nil {
			t.Fatalf("SetTable NaN key with __newindex: %v", err)
		}
		res, err := s.DoString(`return proxy.own, table.concat(writes, ",")`)
		if err != nil || res[0].Int() != 8 || s.FormatValue(res[1]) != "missing=9,2=20,nil=30,nan=40" {
			t.Fatalf("proxy state mismatch: %v, %v", res, err)
		}

		// Non-table indexing (string metatable __index and named userdata __name error) + depth-2000 parity.
		strVal, _ := s.NewString("abc")
		upperFn, err := s.GetField(strVal, "upper")
		if err != nil || !upperFn.IsFunction() {
			t.Fatalf("string GetField upper: (%v, %v)", upperFn, err)
		}
		udMT, _ := s.NewTable(0, 1)
		udName, _ := s.NewString("Widget")
		_ = udMT.SetString("__name", udName)
		ud, _ := s.NewUserdataWithMeta(struct{}{}, udMT)
		if _, err := s.GetField(ud, "x"); err == nil || err.Error() != "attempt to index a Widget value" {
			t.Fatalf("named ud GetField err = %v", err)
		}
		c2000, _ := s.GetGlobal("c2000")
		if v, err := s.GetField(c2000, "v"); err != nil || v.Int() != 77 {
			t.Fatalf("depth-2000 Go hit: (%v, %v)", v, err)
		}
		if res, err := s.DoString(`return c2000.v`); err != nil || res[0].Int() != 77 {
			t.Fatalf("depth-2000 VM hit: (%v, %v)", res, err)
		}
		c2000m, _ := s.GetGlobal("c2000m")
		if _, err := s.GetField(c2000m, "v"); err == nil || !strings.Contains(err.Error(), "'__index' chain too long") {
			t.Fatalf("depth-2000 miss err = %v", err)
		}

		// Receiver stays alive across table-forwarded __index callbacks that clear globals and run GC.
		for _, mode := range []string{"field", "index", "table"} {
			res, err := s.DoString(`
				local kept = setmetatable({}, { __mode = "v" })
				local mid = setmetatable({}, { __index = function()
					owner = nil
					collectgarbage("collect")
					collectgarbage("collect")
					return kept[1] ~= nil
				end })
				local r = setmetatable({}, { __index = mid })
				kept[1] = r
				owner = r
				return r
			`)
			if err != nil {
				t.Fatal(err)
			}
			var got moelua.Value
			switch mode {
			case "field":
				got, err = s.GetField(res[0], "k")
			case "index":
				got, err = s.GetIndex(res[0], 1)
			case "table":
				k, _ := s.NewString("k")
				got, err = s.GetTable(res[0], k)
			}
			if err != nil || !got.IsTrue() {
				t.Fatalf("receiver survival (%s): got (%v, %v), want true", mode, got, err)
			}
		}
	})

	t.Run("ArithCompareConcatLen", func(t *testing.T) {
		s := mustNewState(t)
		defer s.Close()

		// Arith: unary (a,a) metamethod args, direct string metamethod calls, and bitwise/div0 errors.
		if _, err := s.DoString(`
			local mt = getmetatable("")
			assert(mt.__unm("3") == -3 and mt.__unm("3", "7") == -7 and mt.__add("4") == 8 and mt.__sub("10") == 0 and mt.__mod("7") == 0)
			va = setmetatable({ v = 2 }, {
				__name = "Vec",
				__unm = function(a, b) return a == b and -a.v or 0 end,
				__bnot = function(a, b) return a == b and ~a.v or 0 end,
			})
			b1 = setmetatable({ v = 1 }, { __name = "Box", __eq = function(a, b) return a.v == b.v end, __lt = function(a, b) return a.v < b.v end })
			b2 = setmetatable({ v = 1 }, getmetatable(b1))
			b3 = setmetatable({ v = 2 }, getmetatable(b1))
			getmetatable("").__len = function() return 999 end
			t_str = setmetatable({}, { __len = function(a, b) return a == b and "42" or "bad" end })
			t_flt = setmetatable({}, { __len = function() return 7.5 end })
		`); err != nil {
			t.Fatal(err)
		}
		va, _ := s.GetGlobal("va")
		if got, err := s.Arith(moelua.ArithUnm, va, moelua.Int(99)); err != nil || got.Int() != -2 {
			t.Fatalf("ArithUnm (a,a): (%v, %v)", got, err)
		}
		if got, err := s.Arith(moelua.ArithBNot, va, moelua.Int(99)); err != nil || got.Int() != ^int64(2) {
			t.Fatalf("ArithBNot (a,a): (%v, %v)", got, err)
		}
		if _, err := s.Arith(moelua.ArithIDiv, moelua.Int(1), moelua.Int(0)); err == nil || err.Error() != "attempt to divide by zero" {
			t.Fatalf("ArithIDiv 0 err = %v", err)
		}
		if _, err := s.Arith(moelua.ArithBAnd, moelua.Float(3.5), moelua.Int(1)); err == nil || err.Error() != "number has no integer representation" {
			t.Fatalf("ArithBAnd float err = %v", err)
		}

		// Compare: int/float bounds, __eq, __lt, and no __le -> __lt fallback.
		if lt, err := s.Compare(moelua.CompareLT, moelua.Int(math.MaxInt64), moelua.Float(float64(math.MaxInt64))); err != nil || !lt {
			t.Fatalf("MaxInt64 < float(MaxInt64): (%v, %v)", lt, err)
		}
		b1, _ := s.GetGlobal("b1")
		b2, _ := s.GetGlobal("b2")
		b3, _ := s.GetGlobal("b3")
		if eq, err := s.Compare(moelua.CompareEQ, b1, b2); err != nil || !eq {
			t.Fatalf("CompareEQ: (%v, %v)", eq, err)
		}
		if lt, err := s.Compare(moelua.CompareLT, b1, b3); err != nil || !lt {
			t.Fatalf("CompareLT: (%v, %v)", lt, err)
		}
		if _, err := s.Compare(moelua.CompareLE, b1, b3); err == nil || err.Error() != "attempt to compare two Box values" {
			t.Fatalf("CompareLE no fallback err = %v", err)
		}

		// Concat: 0/1 operands, and stack shrink during __concat after collapsing 999 strings.
		if v, err := s.Concat(); err != nil || s.FormatValue(v) != "" {
			t.Fatalf("Concat(): (%v, %v)", v, err)
		}
		if v, err := s.Concat(b1); err != nil || !s.RawEqual(v, b1) {
			t.Fatalf("Concat(1): (%v, %v)", v, err)
		}
		res, err := s.DoString(`return setmetatable({}, { __concat = function(_, b) collectgarbage("collect"); collectgarbage("collect"); return #b end }), "x"`)
		if err != nil {
			t.Fatal(err)
		}
		pins, err := s.PinAll(res[0], res[1])
		if err != nil {
			t.Fatal(err)
		}
		vals := make([]moelua.Value, 1000)
		vals[0] = pins[0].Value()
		for i := 1; i < len(vals); i++ {
			vals[i] = pins[1].Value()
		}
		if got, err := s.Concat(vals...); err != nil || !got.IsInt() || got.Int() != 999 {
			t.Fatalf("Concat stack-shrink GC: (%v, %v)", got, err)
		}
		pins[0].Release()
		pins[1].Release()

		// Len vs LenInt: string ignores __len, raw non-int vs coerced int vs error.
		sv, _ := s.NewString("a\x00bc")
		if lv, err := s.Len(sv); err != nil || lv.Int() != 4 {
			t.Fatalf("string Len: (%v, %v)", lv, err)
		}
		tStr, _ := s.GetGlobal("t_str")
		if lv, err := s.Len(tStr); err != nil || !lv.IsString() || s.FormatValue(lv) != "42" {
			t.Fatalf("Len raw: (%v, %v)", lv, err)
		}
		if n, err := s.LenInt(tStr); err != nil || n != 42 {
			t.Fatalf("LenInt coerced: (%d, %v)", n, err)
		}
		tFlt, _ := s.GetGlobal("t_flt")
		if _, err := s.LenInt(tFlt); err == nil || err.Error() != "object length is not an integer" {
			t.Fatalf("LenInt non-int err = %v", err)
		}
	})

	t.Run("HostBoundaryAndMemLimit", func(t *testing.T) {
		s := mustNewState(t)
		defer s.Close()

		// <close> unwinds cleanly inside metamethod; outer xpcall handler stays isolated on Go recovery.
		_ = s.RegisterFunc("try_add", func(s *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			_, err := s.Arith(moelua.ArithAdd, args[0], moelua.Int(1))
			if err != nil {
				if args[1].IsTrue() {
					return nil, err
				}
				v, _ := s.NewString("recovered:" + err.Error())
				return []moelua.Value{v}, nil
			}
			return nil, nil
		})
		res, err := s.DoString(`
			closed = 0
			bad = setmetatable({}, {
				__add = function()
					local _ <close> = setmetatable({}, { __close = function() closed = closed + 1 end })
					error("boom")
				end,
			})
			local hcalls = 0
			local ok1, r1 = xpcall(function() return try_add(bad, false) end, function(e) hcalls = hcalls + 1; return e end)
			local ok2, r2 = xpcall(function() return try_add(bad, true) end, function(e) hcalls = hcalls + 1; return "H:" .. tostring(e) end)
			return ok1, r1, ok2, r2, closed, hcalls
		`)
		if err != nil || !res[0].IsTrue() || !strings.Contains(s.FormatValue(res[1]), "recovered:") ||
			res[2].IsTrue() || !strings.Contains(s.FormatValue(res[3]), "H:") ||
			res[4].Int() != 2 || res[5].Int() != 1 {
			t.Fatalf("host boundary mismatch: %v, %v", res, err)
		}

		// Pin receiver before GC + tight MemoryLimit; OOM fails cleanly and the same table stays usable after unlock.
		tbl, err := s.NewTable(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		pin, err := s.Pin(tbl.Value())
		if err != nil {
			t.Fatal(err)
		}
		defer pin.Release()
		s.CollectGarbage()
		s.SetMemoryLimit(s.MemoryUsage() + 1024)
		longKey := strings.Repeat("k", 16384)
		if _, err := s.GetField(pin.Value(), longKey); err == nil || !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("GetField OOM err = %v", err)
		}
		if err := s.SetField(pin.Value(), longKey, moelua.Int(1)); err == nil || !strings.Contains(err.Error(), "not enough memory") {
			t.Fatalf("SetField OOM err = %v", err)
		}
		s.SetMemoryLimit(0)
		if err := s.SetField(pin.Value(), longKey, moelua.Int(77)); err != nil {
			t.Fatalf("SetField after unlock: %v", err)
		}
		if got, err := s.GetField(pin.Value(), longKey); err != nil || got.Int() != 77 {
			t.Fatalf("GetField after unlock: (%v, %v)", got, err)
		}

		// Receiver survives table-forwarded __newindex typed-array promotion emergency GC.
		for _, useFloat := range []bool{false, true} {
			ps := mustNewState(t)
			res, err := ps.DoString(`collectgarbage("stop"); b = {}; for i = 1, 512 do b[i] = i end; k = setmetatable({}, { __mode = "v" }); local r = setmetatable({}, { __newindex = b }); k[1] = r; return r`)
			val, _ := ps.NewString("x")
			for range 32 {
				_, _ = ps.NewString(strings.Repeat("g", 1024))
			}
			ps.SetMemoryLimit(ps.MemoryUsage() + 1)
			if err == nil {
				if useFloat {
					err = ps.SetTable(res[0], moelua.Float(1.0), val)
				} else {
					err = ps.SetIndex(res[0], 1, val)
				}
			}
			ps.SetMemoryLimit(0)
			if err == nil {
				_, err = ps.DoString(`assert(k[1] ~= nil and b[1] == "x")`)
			}
			ps.Close()
			if err != nil {
				t.Fatalf("forwarded __newindex array promotion (float=%v): %v", useFloat, err)
			}
		}

		// Weak-value metatable closures must survive emergency GC when PinTemp spills past inline slots.
		for _, mm := range []string{"__len", "__index", "__newindex"} {
			ws := mustNewState(t)
			_ = ws.RegisterFunc("nest_call", func(s *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
				if depth := args[0].Int(); depth > 0 {
					v, err := s.GetIndex(args[1], depth-1)
					return []moelua.Value{v}, err
				}
				for range 32 {
					if _, err := s.NewString(strings.Repeat("g", 1024)); err != nil {
						return nil, err
					}
				}
				usage := s.MemoryUsage()
				s.SetMemoryLimit(usage + 1)
				defer s.SetMemoryLimit(0)
				var err error
				switch mm {
				case "__len":
					_, err = s.Len(args[2])
				case "__index":
					_, err = s.GetIndex(args[2], 1)
				default:
					err = s.SetIndex(args[2], 1, moelua.Int(2))
				}
				if err == nil && s.MemoryUsage() >= usage {
					err = fmt.Errorf("expected emergency GC on weak %s spill", mm)
				}
				return nil, err
			})
			_, err := ws.DoString(fmt.Sprintf(`
				collectgarbage("stop")
				called = 0
				mt = setmetatable({}, { __mode = "v" })
				owner = setmetatable({}, mt)
				mt[%q] = function() called = 77; return 77 end
				outer = setmetatable({}, { __index = function(t, k) return nest_call(k, t, owner) end })
				return outer[8]
			`, mm))
			called, gerr := ws.GetGlobal("called")
			ws.Close()
			if err != nil || gerr != nil || called.Int() != 77 {
				t.Fatalf("weak %s spill GC: err=%v gerr=%v called=%v", mm, err, gerr, called)
			}
		}
	})
}

type gcOnTabWriter struct {
	s   *moelua.State
	buf bytes.Buffer
}

func (w *gcOnTabWriter) Write(p []byte) (int, error) {
	if w.s != nil && len(p) == 1 && p[0] == '\t' {
		if err := w.s.CollectGarbage(); err != nil {
			return 0, err
		}
	}
	return w.buf.Write(p)
}

func TestConvCheckFormatAndPrintBilling(t *testing.T) {
	t.Run("HostConversionsStringifyAndNUL", func(t *testing.T) {
		s := mustNewState(t)

		// lua_stringtonumber stops at first NUL; Lua-string ToNumber/ToInteger reject embedded NUL.
		if v, ok := s.StringToNumber("123\x00bad"); !ok || !v.IsInt() || v.Int() != 123 {
			t.Fatalf("StringToNumber(NUL) = (%v, %v)", v, ok)
		}
		nulStr, err := s.NewString("123\x00bad")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := s.ToNumber(nulStr); ok {
			t.Fatal("ToNumber should reject Lua string with embedded NUL")
		}
		if _, ok := s.ToInteger(nulStr); ok {
			t.Fatal("ToInteger should reject Lua string with embedded NUL")
		}
		if err := s.Errorf("progress: 100%%"); err == nil || err.Error() != "progress: 100%" {
			t.Fatalf("Errorf(100%%%%) = %v", err)
		}
		optVal, err := s.NewString("set")
		if err != nil {
			t.Fatal(err)
		}
		if idx, err := s.CheckOption([]moelua.Value{optVal}, 1, []string{"set\x00suffix", "end"}); err != nil || idx != 0 {
			t.Fatalf("CheckOption(NUL option) = (%d, %v)", idx, err)
		}

		res, err := s.DoString(`return setmetatable({}, {__name = "Foo\0Bar"}), setmetatable({}, {__tostring = function() return 99 end})`)
		if err != nil || len(res) != 2 {
			t.Fatalf("setup failed: %v", err)
		}
		pins, err := s.PinAll(res...)
		if err != nil {
			t.Fatal(err)
		}
		gotNul, err := s.ToStringValue(res[0])
		if err != nil || !strings.HasPrefix(gotNul, "Foo: 0x") {
			t.Fatalf("ToStringValue(nulName) = (%q, %v)", gotNul, err)
		}
		gotNum, err := s.ToStringValue(res[1])
		if err != nil || gotNum != "99" {
			t.Fatalf("ToStringValue(numTS) = (%q, %v)", gotNum, err)
		}
		gotType := s.ObjTypeName(res[0])
		if gotType != "Foo" {
			t.Fatalf("ObjTypeName(nulName) = %q", gotType)
		}
		for _, h := range pins {
			h.Release()
		}
		if err := s.CollectGarbage(); err != nil {
			t.Fatal(err)
		}
		s.Close()
		if !strings.HasPrefix(gotNul, "Foo: 0x") || gotType != "Foo" || s.FormatValue(moelua.Int(1)) != "" {
			t.Fatalf("post-Close stability/empty check failed: %q / %q", gotNul, gotType)
		}
	})

	t.Run("FrameIsolationAndCaughtHostErrors", func(t *testing.T) {
		s := mustNewState(t)
		defer s.Close()

		if err := s.RegisterFunc("probe", func(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
			if err := st.CheckStack(20000, "grow"); err != nil {
				return nil, err
			}
			// Synthetic slice at index 1 must NOT overwrite live frame slot #1 ("op").
			if syn, err := st.CheckString([]moelua.Value{moelua.Int(777)}, 1); err != nil || syn != "777" {
				return nil, fmt.Errorf("synthetic CheckString = (%q, %v)", syn, err)
			}
			a1, err := st.CheckAny(args, 1)
			if err != nil || st.FormatValue(a1) != "op" {
				return nil, fmt.Errorf("slot #1 clobbered: %q %v", st.FormatValue(a1), err)
			}
			str2, err := st.CheckString(args, 2)
			if err != nil || str2 != "123" {
				return nil, fmt.Errorf("slot #2 CheckString = (%q, %v)", str2, err)
			}
			a2, err := st.CheckAny(args, 2)
			if err != nil || !a2.IsString() {
				return nil, fmt.Errorf("slot #2 not coerced in-place: %v %v", a2.Type(), err)
			}
			// Catching a host Check* error must NOT leave leftover error slots on the active frame.
			if _, err := st.CheckInteger(args, 1); err == nil {
				return nil, fmt.Errorf("expected integer error")
			}
			return st.Call(args[2])
		}); err != nil {
			t.Fatal(err)
		}

		res, err := s.DoStringNamed("@check.lua", `
			return probe("op", 123, function()
				local k = debug.getlocal(2, 4)
				return k == nil
			end)
		`)
		if err != nil || len(res) != 1 || !res[0].IsTrue() {
			t.Fatalf("leftover frame slot = (%v, %v), want true (no slot #4)", res, err)
		}

		var hookWhere string
		if err := s.SetHostHook(func(h *moelua.State, _ moelua.HookEvent, _ int) error {
			if hookWhere == "" {
				hookWhere = h.Where(0)
			}
			return nil
		}, moelua.HookMaskLine, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoStringNamed("@where0.lua", "local x = 1\nreturn x"); err != nil {
			t.Fatal(err)
		}
		if hookWhere != "where0.lua:1: " {
			t.Fatalf("Where(0) in line hook = %q, want %q", hookWhere, "where0.lua:1: ")
		}
	})

	t.Run("PrintBudgetPartialOrderAndExternalRoot", func(t *testing.T) {
		out := &gcOnTabWriter{}
		s, err := moelua.New(moelua.WithOutput(out))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		out.s = s

		// 1. Custom writer running CollectGarbage() on '\t' must not reclaim __tostring external string before write.
		released := false
		if err := s.RegisterFunc("show_ext", func(st *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			v, err := st.NewExternalString([]byte("visible"), func(b []byte) {
				released = true
				clear(b)
			})
			return []moelua.Value{v}, err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`print("a", setmetatable({}, {__tostring = show_ext}))`); err != nil {
			t.Fatal(err)
		}
		if out.buf.String() != "a\tvisible\n" || released {
			t.Fatalf("print external root: out=%q released=%v", out.buf.String(), released)
		}

		// 2. Failure on arg 2 must NOT emit trailing '\t' (lbaselib.c:28-35).
		out.s = nil
		out.buf.Reset()
		_, err = s.DoString(`print("ok", setmetatable({}, {__tostring = function() return {} end}))`)
		if err == nil || !strings.Contains(err.Error(), "'__tostring' must return a string") {
			t.Fatalf("expected __tostring error, got %v", err)
		}
		if out.buf.String() != "ok" {
			t.Fatalf("print output before arg 2 error = %q, want %q", out.buf.String(), "ok")
		}

		// 3. Under tight cap at current usage, print(existing) succeeds while print(table/new number) fail OOM.
		out.buf.Reset()
		res, err := s.DoString(`return print, "already_interned_print_str", {}`)
		if err != nil || len(res) != 3 {
			t.Fatalf("setup failed: %v", err)
		}
		pins, err := s.PinAll(res...)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			for _, h := range pins {
				h.Release()
			}
		}()
		if err := s.CollectGarbage(); err != nil {
			t.Fatal(err)
		}
		s.SetMemoryLimit(s.MemoryUsage())
		defer s.SetMemoryLimit(0)

		if _, err := s.Call(res[0], res[1]); err != nil {
			t.Fatalf("print(existing) failed under tight cap: %v", err)
		}
		if out.buf.String() != "already_interned_print_str\n" {
			t.Fatalf("print(existing) = %q", out.buf.String())
		}
		for _, val := range []moelua.Value{res[2], moelua.Int(987654321012345)} {
			if _, err := s.Call(res[0], val); err == nil {
				t.Fatalf("expected OOM for print(%v)", val.Type())
			} else if kind, ok := moelua.ErrorKindOf(err); !ok || kind != moelua.ErrorMemory {
				t.Fatalf("print(%v) err = %v (kind=%v ok=%v), want ErrorMemory", val.Type(), err, kind, ok)
			}
		}
	})
}

func TestWarning(t *testing.T) {
	type frag struct {
		msg    string
		toCont bool
	}

	// 1. Go Warning / SetWarnings share the 3-state default handler with Lua warn(),
	// including trailing-@on recovery from warnfoff, NUL truncation, and WithErrorOutput(nil).
	t.Run("go_lua_shared_state_and_nil_output", func(t *testing.T) {
		var buf bytes.Buffer
		s := mustNewState(t, moelua.WithErrorOutput(&buf))
		defer s.Close()

		s.Warning("go:", true)
		if _, err := s.DoString(`
			warn("lua", "!")
			warn("@off")
			warn("@on", "YYY", "@on")
			warn("back")
			warn("@off\0tail")
			warn("silenced_by_nul_off")
			warn("\0@on")
		`); err != nil {
			t.Fatal(err)
		}
		s.Warning("still_off", false)
		s.SetWarnings(true)
		s.Warning("re", true)
		s.Warning("enabled\x00drop", false)
		s.SetWarnings(false)
		s.Warning("off_again", false)
		s.Warning("@on", false)
		s.Warning("final", false)

		want := "Lua warning: go:lua!\nLua warning: back\nLua warning: reenabled\nLua warning: final\n"
		if got := buf.String(); got != want {
			t.Fatalf("default warning output mismatch:\ngot:\n%q\nwant:\n%q", got, want)
		}

		// WithWarnings(false) starts OFF; WithErrorOutput(nil) silences output while advancing state.
		var buf2 bytes.Buffer
		s2 := mustNewState(t, moelua.WithWarnings(false), moelua.WithErrorOutput(nil))
		defer s2.Close()
		s2.Warning("muted_off", false)
		s2.Warning("@on", false)
		s2.Warning("muted_partial", true)
		s2.Warning("muted_end", false)
		s2.SetErrorOutput(&buf2)
		s2.Warning("visible_fresh", false)
		if got := buf2.String(); got != "Lua warning: visible_fresh\n" {
			t.Fatalf("nil errOut state transition mismatch: %q", got)
		}
	})

	// 2. Custom WarnFunc receives raw fragments, supports mid-warning switching and SetWarnFunc(nil)
	// restoration, isolates borrowed external strings, preserves __gc 5-fragment ordering and GC
	// context, and stops cleanly on reentrant Close().
	t.Run("custom_warn_func_and_gc_finalizer_errors", func(t *testing.T) {
		var got, switched []frag
		var s *moelua.State
		s = mustNewState(t, moelua.WithWarnings(false), moelua.WithWarnFunc(func(msg string, toCont bool) {
			got = append(got, frag{msg, toCont})
			if msg == "switch" {
				s.SetWarnFunc(func(m string, c bool) {
					switched = append(switched, frag{m, c})
				})
			}
		}))
		defer s.Close()

		if _, err := s.DoString(`
			warn("@off")
			warn("p1", 42, "p3")
			assert(not pcall(warn, "never", {}))
			warn("switch", "next", "last")
		`); err != nil {
			t.Fatal(err)
		}
		wantGot := []frag{
			{"@off", false},
			{"p1", true}, {"42", true}, {"p3", false},
			{"switch", true},
		}
		wantSwitched := []frag{{"next", true}, {"last", false}}
		if !slices.Equal(got, wantGot) || !slices.Equal(switched, wantSwitched) {
			t.Fatalf("handler fragments mismatch: got=%v switched=%v", got, switched)
		}

		// SetWarnFunc(nil) restores default handler preserving WithWarnings(false).
		var defBuf bytes.Buffer
		s.SetErrorOutput(&defBuf)
		s.SetWarnFunc(nil)
		s.Warning("still_off_default", false)
		s.SetWarnings(true)
		s.Warning("default_restored", false)
		if defBuf.String() != "Lua warning: default_restored\n" {
			t.Fatalf("SetWarnFunc(nil) restore mismatch: %q", defBuf.String())
		}

		// __gc finalizer errors emit 5 fragments during GC and Close(), and external string
		// fragments remain intact after backing mutation on release.
		var gcFrags []frag
		s.SetWarnFunc(func(msg string, toCont bool) {
			gcFrags = append(gcFrags, frag{msg, toCont})
		})
		extVal, err := s.NewExternalString([]byte("ext-warn"), func(b []byte) { copy(b, "MUTATED!") })
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetGlobal("EXT_W", extVal); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DoString(`
			warn(EXT_W)
			EXT_W = nil
			do
				local a = setmetatable({}, {__gc = function() error("gc_boom", 0) end})
				local b = setmetatable({}, {__gc = function() error({}) end})
				a, b = nil, nil
			end
			collectgarbage()
			keep_close = setmetatable({}, {__gc = function() error("close_boom", 0) end})
		`); err != nil {
			t.Fatal(err)
		}
		s.Close()

		wantSeq := []frag{
			{"ext-warn", false},
			{"error in ", true}, {"__gc", true}, {" (", true}, {"error object is not a string", true}, {")", false},
			{"error in ", true}, {"__gc", true}, {" (", true}, {"gc_boom", true}, {")", false},
			{"error in ", true}, {"__gc", true}, {" (", true}, {"close_boom", true}, {")", false},
		}
		if !slices.Equal(gcFrags, wantSeq) {
			t.Fatalf("__gc warning fragments mismatch:\ngot:  %v\nwant: %v", gcFrags, wantSeq)
		}

		// Reentrant Close() inside WarnFunc stops multi-arg warn() cleanly with ErrStateClosed.
		var closeFrags []string
		var sClose *moelua.State
		sClose = mustNewState(t, moelua.WithWarnFunc(func(msg string, _ bool) {
			closeFrags = append(closeFrags, msg)
			sClose.Close()
		}))
		if _, err := sClose.DoString(`warn("stop", "never")`); !errors.Is(err, moelua.ErrStateClosed) {
			t.Fatalf("reentrant Close in WarnFunc: err=%v, want ErrStateClosed", err)
		}
		if !slices.Equal(closeFrags, []string{"stop"}) {
			t.Fatalf("reentrant Close emitted extra fragments: %v", closeFrags)
		}
	})

	// 3. Template inherits normalized setup warnMode, drops setup WarnFunc, and isolates clones.
	t.Run("template_clone_isolation", func(t *testing.T) {
		var setupFrags []string
		tmpl, err := moelua.NewTemplate(func(s *moelua.State) error {
			s.Warning("during_setup", false)
			s.SetWarnings(false)
			return nil
		}, moelua.WithWarnFunc(func(msg string, _ bool) {
			setupFrags = append(setupFrags, msg)
		}))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(setupFrags, []string{"during_setup"}) {
			t.Fatalf("setup WarnFunc mismatch: %v", setupFrags)
		}

		var b1, b2 bytes.Buffer
		c1, err := tmpl.NewState(moelua.WithErrorOutput(&b1))
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()
		c2, err := tmpl.NewState(moelua.WithErrorOutput(&b2), moelua.WithWarnings(true))
		if err != nil {
			t.Fatal(err)
		}
		defer c2.Close()

		c1.Warning("off_in_c1", false)
		c1.SetWarnings(true)
		c1.Warning("on_in_c1", false)
		c2.Warning("on_in_c2", false)
		if len(setupFrags) != 1 || b1.String() != "Lua warning: on_in_c1\n" || b2.String() != "Lua warning: on_in_c2\n" {
			t.Fatalf("clone isolation mismatch: setup=%v b1=%q b2=%q", setupFrags, b1.String(), b2.String())
		}

		tmplCont, err := moelua.NewTemplate(func(s *moelua.State) error {
			s.Warning("unterminated", true)
			return nil
		}, moelua.WithErrorOutput(nil))
		if err != nil {
			t.Fatal(err)
		}
		var bCont bytes.Buffer
		cCont, err := tmplCont.NewState(moelua.WithErrorOutput(&bCont))
		if err != nil {
			t.Fatal(err)
		}
		defer cCont.Close()
		cCont.Warning("clean_start", false)
		if bCont.String() != "Lua warning: clean_start\n" {
			t.Fatalf("template cont normalization mismatch: %q", bCont.String())
		}
	})
}

func BenchmarkTableSet(b *testing.B) {
	s := mustNewState(b)
	defer s.Close()
	tbl, err := s.NewTable(0, 0)
	if err != nil {
		b.Fatal(err)
	}
	if err := s.SetGlobal("t", tbl.Value()); err != nil {
		b.Fatal(err)
	}
	key, err := s.NewString("field")
	if err != nil {
		b.Fatal(err)
	}
	val, err := s.NewString("value")
	if err != nil {
		b.Fatal(err)
	}
	_ = tbl.Set(key, val)
	_ = tbl.SetInt(1, moelua.Int(1))

	b.Run("Set_StrVal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = tbl.Set(key, val)
		}
	})
	b.Run("SetInt_Imm", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = tbl.SetInt(1, moelua.Int(42))
		}
	})
	b.Run("SetString_Imm", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = tbl.SetString("field", moelua.Int(42))
		}
	})
}
