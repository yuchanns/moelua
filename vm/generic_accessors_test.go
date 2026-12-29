package vm

import (
	"errors"
	"testing"

	"github.com/yuchanns/moelua/internal/arena"
)

func TestStateGenericHostAndUserdataData(t *testing.T) {
	type hostBox struct{ name string }
	type udBox struct{ count int }

	var nilState *State
	if _, ok := nilState.Host[*hostBox](); ok {
		t.Fatalf("nil State.Host returned ok=true")
	}
	if _, ok := nilState.UserdataData[*udBox](nil); ok {
		t.Fatalf("nil State.UserdataData returned ok=true")
	}

	s, err := NewStateWithLibs(LibNone, true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, ok := s.Host[*hostBox](); ok {
		t.Fatalf("unset Host returned ok=true")
	}
	h := &hostBox{name: "alpha"}
	s.SetHost(h)
	if got, ok := s.Host[*hostBox](); !ok || got != h {
		t.Fatalf("Host[*hostBox]() = (%v, %v), want (%v, true)", got, ok, h)
	}
	if _, ok := s.Host[string](); ok {
		t.Fatalf("Host[string]() unexpectedly matched *hostBox")
	}
	s.SetHost(nil)
	if _, ok := s.Host[*hostBox](); ok {
		t.Fatalf("cleared Host returned ok=true")
	}

	if _, ok := s.UserdataData[*udBox](nil); ok {
		t.Fatalf("UserdataData(nil) returned ok=true")
	}

	box := &udBox{count: 42}
	udVal, err := s.NewUserdata(box, 0)
	if err != nil {
		t.Fatalf("NewUserdata: %v", err)
	}
	ud := s.AsUserdata(udVal)
	if got, ok := s.UserdataData[*udBox](ud); !ok || got != box {
		t.Fatalf("UserdataData[*udBox] = (%v, %v), want (%v, true)", got, ok, box)
	}
	if got, ok := s.UserdataData[any](ud); !ok || got != box {
		t.Fatalf("UserdataData[any] = (%v, %v), want (%v, true)", got, ok, box)
	}
	if _, ok := s.UserdataData[string](ud); ok {
		t.Fatalf("UserdataData[string] unexpectedly matched *udBox")
	}

	nilUDVal, err := s.NewUserdata(nil, 0)
	if err != nil {
		t.Fatalf("NewUserdata(nil): %v", err)
	}
	nilUD := s.AsUserdata(nilUDVal)
	if _, ok := s.UserdataData[*udBox](nilUD); ok {
		t.Fatalf("UserdataData[*udBox](nil payload) returned ok=true")
	}
	if got, ok := s.UserdataData[any](nilUD); !ok || got != nil {
		t.Fatalf("UserdataData[any](nil payload) = (%v, %v), want (nil, true)", got, ok)
	}

	s.Close()
	if _, ok := s.UserdataData[any](nilUD); ok {
		t.Fatalf("closed State.UserdataData[any] returned ok=true")
	}
	if err := s.SetUserdataData(nilUD, "x"); !errors.Is(err, ErrStateClosed) {
		t.Fatalf("closed State.SetUserdataData err = %v, want ErrStateClosed", err)
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func enterSweepAllGC(t *testing.T, s *State) {
	t.Helper()
	mustNoErr(t, s.CollectFull())
	_, err := s.SetGCParam(GCParamStepMul, 1)
	mustNoErr(t, err)
	mustNoErr(t, s.StopGC())
	// Allocate one table ahead of the target on allgc (matching gc.lua:591).
	a, err := s.NewTable(0, 0)
	mustNoErr(t, err)
	mustNoErr(t, s.SetGlobalMM("A", TableValue(a)))
	for range 10000 {
		if s.collector.State() == arena.GCSSwpAllGC {
			return
		}
		_, err = s.StepGC(0)
		mustNoErr(t, err)
	}
	t.Fatalf("failed to enter GCSSwpAllGC, state=%d", s.collector.State())
}

// TestUserdataWriteBarrierAndGC verifies PUC-Rio Lua 5.5.1 userdata GC invariants:
// generational backward barrier age evolution (testes/gengc.lua:135-159),
// sweep-phase backward barrier turning black userdata gray (testes/gc.lua:587-599),
// and 0-uvalue leaf marking + SetMetatableOf forward barrier (lgc.c:356-363, lapi.c:985-991).
func TestUserdataWriteBarrierAndGC(t *testing.T) {
	// 1. Generational backward barrier (testes/gengc.lua:135-159).
	t.Run("generational_barrierback", func(t *testing.T) {
		s, err := NewStateWithLibs(LibBase|LibDebug, true, 0, nil)
		mustNoErr(t, err)
		defer s.Close()
		_, err = s.SetGCMode(GCGenerational)
		mustNoErr(t, err)

		uVal, err := s.NewUserdata("gen", 1)
		mustNoErr(t, err)
		mustNoErr(t, s.SetGlobalMM("U", uVal))
		mustNoErr(t, s.CollectFull())
		u := s.asUserdata(uVal)
		if u.hdr.Age() != arena.AgeOld || !u.hdr.IsBlack() {
			t.Fatalf("after full GC: age=%d black=%v, want AgeOld black", u.hdr.Age(), u.hdr.IsBlack())
		}

		// Storing an old/black value must leave U at AgeOld (lgc.h:luaC_barrierback).
		oldTbl, err := s.NewTable(0, 1)
		mustNoErr(t, err)
		mustNoErr(t, s.SetGlobalMM("OLD_T", TableValue(oldTbl)))
		mustNoErr(t, s.CollectFull())
		if !s.SetUserdataUValue(u, 0, TableValue(oldTbl)) || u.hdr.Age() != arena.AgeOld || !u.hdr.IsBlack() {
			t.Fatalf("storing black value mutated U: age=%d black=%v", u.hdr.Age(), u.hdr.IsBlack())
		}

		// Storing a new/white table turns U gray/AgeTouched1 while keeping table AgeNew/white.
		newTbl, err := s.NewTable(1, 0)
		mustNoErr(t, err)
		mustNoErr(t, newTbl.RawSetInt(s, 1, IntValue(234)))
		if !s.SetUserdataUValue(u, 0, TableValue(newTbl)) {
			t.Fatal("SetUserdataUValue(newTbl) failed")
		}
		if u.hdr.Age() != arena.AgeTouched1 || !u.hdr.IsGray() || newTbl.hdr.Age() != arena.AgeNew || !newTbl.hdr.IsWhite() {
			t.Fatalf("after barrierback: U(age=%d,gray=%v) T(age=%d,white=%v)",
				u.hdr.Age(), u.hdr.IsGray(), newTbl.hdr.Age(), newTbl.hdr.IsWhite())
		}

		// Minor 1: U -> AgeTouched2 (black), T -> AgeSurvival.
		_, err = s.StepGC(0)
		mustNoErr(t, err)
		if u.hdr.Age() != arena.AgeTouched2 || !u.hdr.IsBlack() || newTbl.hdr.Age() != arena.AgeSurvival {
			t.Fatalf("after minor 1: U(age=%d,black=%v) T(age=%d)", u.hdr.Age(), u.hdr.IsBlack(), newTbl.hdr.Age())
		}

		// Minor 2: U -> AgeOld (black), T -> AgeOld1, payload intact.
		_, err = s.StepGC(0)
		mustNoErr(t, err)
		if u.hdr.Age() != arena.AgeOld || !u.hdr.IsBlack() || newTbl.hdr.Age() != arena.AgeOld1 {
			t.Fatalf("after minor 2: U(age=%d,black=%v) T(age=%d)", u.hdr.Age(), u.hdr.IsBlack(), newTbl.hdr.Age())
		}
		if got, ok := s.UserdataUValue(u, 0); !ok || s.asTable(got).RawGetInt(s, 1) != IntValue(234) {
			t.Fatalf("uservalue corrupted after promotion: %v (%v)", got, ok)
		}
	})

	// 2. Sweep-phase backward barrier (testes/gc.lua:587-599).
	t.Run("incremental_sweep_barrierback", func(t *testing.T) {
		s, err := NewStateWithLibs(LibBase|LibDebug, true, 0, nil)
		mustNoErr(t, err)
		defer s.Close()
		uVal, err := s.NewUserdata(nil, 1)
		mustNoErr(t, err)
		mustNoErr(t, s.SetGlobalMM("U", uVal))
		enterSweepAllGC(t, s)
		u := s.asUserdata(uVal)
		x, err := s.NewTable(1, 0)
		mustNoErr(t, err)
		mustNoErr(t, x.RawSetInt(s, 1, IntValue(99)))
		if !u.hdr.IsBlack() || !x.hdr.IsWhite() {
			t.Fatalf("unexpected pre-barrier colors: U.black=%v x.white=%v", u.hdr.IsBlack(), x.hdr.IsWhite())
		}
		if !s.SetUserdataUValue(u, 0, TableValue(x)) || !u.hdr.IsGray() {
			t.Fatalf("expected sweep-phase SetUserdataUValue to turn U gray (gc.lua:598), mark=0x%x", u.hdr.Mark)
		}
		mustNoErr(t, s.RestartGC())
		mustNoErr(t, s.CollectFull())
		if got, ok := s.UserdataUValue(u, 0); !ok || s.asTable(got).RawGetInt(s, 1) != IntValue(99) {
			t.Fatalf("x lost after sweep-phase barrier: %v (%v)", got, ok)
		}
	})

	// 3. 0-uvalue leaf marking + SetMetatableOf forward barrier before finalizer registration.
	t.Run("zero_uv_metatable_forward_barrier", func(t *testing.T) {
		s, err := NewStateWithLibs(LibBase, true, 0, nil)
		mustNoErr(t, err)
		defer s.Close()
		_, err = s.SetGCMode(GCGenerational)
		mustNoErr(t, err)
		uVal, err := s.NewUserdata(nil, 0)
		mustNoErr(t, err)
		mustNoErr(t, s.SetGlobalMM("U0", uVal))
		mustNoErr(t, s.CollectFull())

		mt, err := s.NewTable(0, 2)
		mustNoErr(t, err)
		finRan := false
		finFn, err := s.NewNative(&NativeFunc{
			Name: "fin",
			Fn: func(_ *State, _ []Value) ([]Value, error) {
				finRan = true
				return nil, nil
			},
		})
		mustNoErr(t, err)
		mustNoErr(t, mt.RawSetStr(s, s.intern.tms[TMGC], finFn))
		mustNoErr(t, s.SetMetatableOf(uVal, mt))
		if mt.hdr.Age() != arena.AgeOld0 {
			t.Fatalf("expected forward barrier to promote white mt to AgeOld0, got age=%d", mt.hdr.Age())
		}
		_, err = s.StepGC(0)
		mustNoErr(t, err)
		if s.GetMetatableOf(uVal) != mt {
			t.Fatal("metatable lost after minor GC")
		}
		mustNoErr(t, s.SetGlobalMM("U0", NilValue()))
		mustNoErr(t, s.CollectFull())
		if !finRan {
			t.Fatal("expected __gc finalizer on 0-uvalue userdata to run")
		}
	})
}

// TestNativeUpvalueWriteBarrier verifies PUC-Rio Lua 5.5.1 C-closure upvalue forward write
// barrier invariants (lapi.c:261 luaC_barrier / lgc.c:236-247) in both generational and
// incremental sweep phases.
func TestNativeUpvalueWriteBarrier(t *testing.T) {
	newSetter := func(s *State) (Value, error) {
		return s.NewNativeWithUpvals(&NativeFunc{
			Name: "set_uv",
			FastFn: func(st *State, args []Value) (Value, error) {
				if len(args) > 0 {
					if !st.SetCurrentUpvalue(0, args[0]) {
						return NilValue(), errors.New("SetCurrentUpvalue failed")
					}
				}
				v, _ := st.CurrentUpvalue(0)
				return v, nil
			},
		}, []Value{NilValue()})
	}

	t.Run("generational_forward_barrier", func(t *testing.T) {
		s, err := NewStateWithLibs(LibBase, true, 0, nil)
		mustNoErr(t, err)
		defer s.Close()
		_, err = s.SetGCMode(GCGenerational)
		mustNoErr(t, err)
		fn, err := newSetter(s)
		mustNoErr(t, err)
		mustNoErr(t, s.SetGlobalMM("FN", fn))
		mustNoErr(t, s.CollectFull())
		an := s.asArenaNative(fn)
		if an.hdr.Age() != arena.AgeOld || !an.hdr.IsBlack() {
			t.Fatalf("after full GC: age=%d black=%v, want AgeOld black", an.hdr.Age(), an.hdr.IsBlack())
		}
		tbl, err := s.NewTable(1, 0)
		mustNoErr(t, err)
		tbl.RawSetInt(s, 1, IntValue(321))
		_, err = s.Call1(fn, TableValue(tbl))
		mustNoErr(t, err)
		if tbl.hdr.Age() != arena.AgeOld0 {
			t.Fatalf("expected forward barrier to promote white upvalue table to AgeOld0, got age=%d", tbl.hdr.Age())
		}
		_, err = s.StepGC(0)
		mustNoErr(t, err)
		got, err := s.Call1(fn)
		mustNoErr(t, err)
		if s.asTable(got).RawGetInt(s, 1) != IntValue(321) {
			t.Fatalf("upvalue table lost after minor GC: %v", got)
		}
	})

	t.Run("incremental_sweep_forward_barrier", func(t *testing.T) {
		s, err := NewStateWithLibs(LibBase, true, 0, nil)
		mustNoErr(t, err)
		defer s.Close()
		fn, err := newSetter(s)
		mustNoErr(t, err)
		mustNoErr(t, s.SetGlobalMM("FN", fn))
		enterSweepAllGC(t, s)
		an := s.asArenaNative(fn)
		tbl, err := s.NewTable(1, 0)
		mustNoErr(t, err)
		tbl.RawSetInt(s, 1, IntValue(654))
		if !an.hdr.IsBlack() || !tbl.hdr.IsWhite() {
			t.Fatalf("pre-barrier colors: fn.black=%v tbl.white=%v", an.hdr.IsBlack(), tbl.hdr.IsWhite())
		}
		_, err = s.Call1(fn, TableValue(tbl))
		mustNoErr(t, err)
		if !an.hdr.IsWhite() {
			t.Fatalf("expected sweep-phase forward barrier to turn black closure white (lgc.c:245), mark=0x%x", an.hdr.Mark)
		}
		mustNoErr(t, s.RestartGC())
		mustNoErr(t, s.CollectFull())
		got, err := s.Call1(fn)
		mustNoErr(t, err)
		if s.asTable(got).RawGetInt(s, 1) != IntValue(654) {
			t.Fatalf("upvalue table lost after sweep-phase barrier: %v", got)
		}
	})
}
