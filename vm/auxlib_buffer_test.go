package vm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestAuxlibBufferLifecycleAndZeroAllocInline(t *testing.T) {
	s := NewState()
	defer s.Close()

	// 1. Inline buffer <= LUAL_BUFFERSIZE (1024 B) stays stack-resident with zero Go heap allocs.
	_ = s.Intern("hello_world!") // warm short string in intern table so Result hits existing slot
	allocs := testing.AllocsPerRun(100, func() {
		var b Buffer
		b.init(s)
		_, err := b.WriteString("hello_")
		if err != nil {
			t.Fatal(err)
		}
		if err := b.WriteByte('w'); err != nil {
			t.Fatal(err)
		}
		_, err = b.Write([]byte("orld!"))
		if err != nil {
			t.Fatal(err)
		}
		v, err := b.Result()
		b.Close() // idempotent after Result
		if err != nil || s.strOf(v) != "hello_world!" {
			t.Fatalf("unexpected inline Result: v=%v err=%v", v, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("stack Buffer inline path allocated %.1f allocs/run, want 0", allocs)
	}

	// 2. Large buffer (> 1024 B) promotes to external string without inflating GCCount().
	b, err := s.NewBuffer(128)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	chunk := strings.Repeat("abcdef0123456789", 128) // 2048 B
	if _, err := b.WriteString(chunk); err != nil {
		t.Fatal(err)
	}
	b.Sub(4)
	if b.Len() != len(chunk)-4 {
		t.Fatalf("Len after Sub(4) = %d, want %d", b.Len(), len(chunk)-4)
	}
	if err := b.AddValue(IntValue(42)); err != nil {
		t.Fatal(err)
	}
	if err := b.AddValue(StringValue(s.Intern("_end"))); err != nil {
		t.Fatal(err)
	}
	if err := b.AddGSub("foo-bar-foo", "foo", "baz"); err != nil {
		t.Fatal(err)
	}
	v, err := b.Result()
	if err != nil {
		t.Fatal(err)
	}
	want := chunk[:len(chunk)-4] + "42_endbaz-bar-baz"
	if got := s.strOf(v); got != want {
		t.Fatalf("large Buffer mismatch: len=%d want=%d", len(got), len(want))
	}
	if s.tempBytes != 0 {
		t.Fatalf("tempBytes leaked after Result: %d", s.tempBytes)
	}

	// 3. PrepSize / ResultSize workflow.
	var bp Buffer
	bp.init(s)
	defer bp.Close()
	dst, err := bp.PrepSize(5)
	if err != nil {
		t.Fatal(err)
	}
	copy(dst, "moelu")
	vp, err := bp.ResultSize(5)
	if err != nil || s.strOf(vp) != "moelu" {
		t.Fatalf("PrepSize/ResultSize = (%v, %v), want moelu", vp, err)
	}

	// 4. MAX_SIZE overflow and SetMemoryLimit OOM both clean up tempBytes.
	var bov Buffer
	bov.init(s)
	defer bov.Close()
	if _, err := bov.PrepSize(maxLuaSize); err == nil || !strings.Contains(s.FormatError(err), "resulting string too large") {
		t.Fatalf("PrepSize(maxLuaSize) err = %q, want resulting string too large", s.FormatError(err))
	}
	if _, err := bov.PrepSize(-1); err == nil || !strings.Contains(s.FormatError(err), "resulting string too large") {
		t.Fatalf("PrepSize(-1) err = %q, want resulting string too large", s.FormatError(err))
	}

	sLim := NewState()
	defer sLim.Close()
	sLim.SetMemoryLimit(4096)
	var blim Buffer
	blim.init(sLim)
	if _, err := blim.PrepSize(64 * 1024); err == nil || !strings.Contains(sLim.FormatError(err), "not enough memory") {
		t.Fatalf("PrepSize under memlimit err = %q, want not enough memory", sLim.FormatError(err))
	}
	blim.Close()
	if sLim.tempBytes != 0 {
		t.Fatalf("tempBytes leaked after OOM Close: %d", sLim.tempBytes)
	}
}

func TestAuxlibCorePrimitivesAndFastCallErrors(t *testing.T) {
	s := NewState()
	defer s.Close()

	// 1. Check/Opt/CheckOption/Metatable/Userdata/SubTable/TableRef/PushFString.
	mt, created, err := s.NewMetatable("test.box")
	if err != nil || !created || mt == nil {
		t.Fatalf("NewMetatable first call = (%v, %v, %v)", mt, created, err)
	}
	mt2, created2, err := s.NewMetatable("test.box")
	if err != nil || created2 || mt2 != mt {
		t.Fatalf("NewMetatable second call = (%v, %v, %v), want reuse", mt2, created2, err)
	}
	if s.GetMetatableByName("test.box") != mt {
		t.Fatalf("GetMetatableByName mismatch")
	}

	type box struct{ n int }
	udVal, err := s.TryNewUserdata(&box{n: 99}, 0)
	if err != nil {
		t.Fatal(err)
	}
	ud := s.asUserdata(udVal)
	if err := s.SetMetatableByName(udVal, "test.box"); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.TestUserdataRaw(udVal, "test.box"); !ok || got != ud {
		t.Fatalf("TestUserdataRaw failed")
	}
	if _, err := s.CheckUserdataRaw([]Value{udVal}, 1, "test.box"); err != nil {
		t.Fatal(err)
	}

	sub, existed, err := s.GetSubTable(s.GlobalEnv(), "my_sub")
	if err != nil || existed || sub == nil {
		t.Fatalf("GetSubTable create = (%v, %v, %v)", sub, existed, err)
	}
	sub2, existed2, err := s.GetSubTable(s.GlobalEnv(), "my_sub")
	if err != nil || !existed2 || sub2 != sub {
		t.Fatalf("GetSubTable reuse = (%v, %v, %v)", sub2, existed2, err)
	}

	refTbl := s.NewTable(0, 4)
	r1, err := s.TableRef(refTbl, IntValue(123))
	if err != nil || r1 <= 0 {
		t.Fatalf("TableRef = (%d, %v)", r1, err)
	}
	if got := refTbl.RawGetInt(s, int64(r1)); got.intVal() != 123 {
		t.Fatalf("TableRef stored = %v, want 123", got)
	}
	s.TableUnref(refTbl, r1)
	r2, err := s.TableRef(refTbl, IntValue(456))
	if err != nil || r2 != r1 {
		t.Fatalf("TableRef reuse slot = %d, want %d (err=%v)", r2, r1, err)
	}

	// RawGetPtr / RawSetPtr
	sentinel := 7
	ptr := unsafe.Pointer(&sentinel)
	if err := refTbl.RawSetPtr(s, ptr, IntValue(77)); err != nil {
		t.Fatal(err)
	}
	if got := refTbl.RawGetPtr(s, ptr); got.intVal() != 77 {
		t.Fatalf("RawGetPtr = %v, want 77", got)
	}

	// PushFString + GSub
	pf, err := s.PushFString("x=%d s=%s f=%f c=%c %%", 7, "ok", 1.5, 'Z')
	if err != nil || s.strOf(pf) != "x=7 s=ok f=1.5 c=Z %" {
		t.Fatalf("PushFString = (%q, %v)", s.strOf(pf), err)
	}
	gs, err := s.GSub("a.b.c", ".", "/")
	if err != nil || s.strOf(gs) != "a/b/c" {
		t.Fatalf("GSub = (%q, %v)", s.strOf(gs), err)
	}

	// Arith / Compare / Concat / Field / Index / Len
	sum, err := s.Arith(OpAdd, IntValue(10), IntValue(32))
	if err != nil || sum.intVal() != 42 {
		t.Fatalf("Arith OpAdd = (%v, %v)", sum, err)
	}
	lt, err := s.Compare(CompareLT, IntValue(1), IntValue(2))
	if err != nil || !lt {
		t.Fatalf("Compare CompareLT = (%v, %v)", lt, err)
	}
	cat, err := s.Concat(StringValue(s.Intern("a")), IntValue(2), StringValue(s.Intern("c")))
	if err != nil || s.strOf(cat) != "a2c" {
		t.Fatalf("Concat = (%v, %v)", cat, err)
	}
	tbl := s.NewTable(0, 2)
	if err := s.SetField(TableValue(tbl), "k", IntValue(5)); err != nil {
		t.Fatal(err)
	}
	if fv, err := s.Field(TableValue(tbl), "k"); err != nil || fv.intVal() != 5 {
		t.Fatalf("Field = (%v, %v)", fv, err)
	}
	if err := s.SetIndexInt(TableValue(tbl), 1, StringValue(s.Intern("v1"))); err != nil {
		t.Fatal(err)
	}
	if ln, err := s.LenInt(TableValue(tbl)); err != nil || ln != 1 {
		t.Fatalf("LenInt = (%d, %v)", ln, err)
	}

	// 2. NewLib + SetFuncs + ClosureUpvalue/SetClosureUpvalue + FastFn ArgError/Where parity.
	lib, err := s.NewLib([]FuncEntry{
		{
			Name: "bump",
			Func: func(st *State, args []Value) ([]Value, error) {
				delta, err := st.OptInt(args, 1, 1)
				if err != nil {
					return nil, err
				}
				cur := st.ClosureUpvalue(1).intVal()
				next := cur + delta
				if !st.SetClosureUpvalue(1, IntValue(next)) {
					return nil, st.RaiseError("failed to update closure upvalue")
				}
				return []Value{IntValue(next)}, nil
			},
		},
		{
			Name: "mode",
			Func1: func(st *State, args []Value) (Value, error) {
				idx, err := st.CheckOption(args, 1, "fast", []string{"fast", "slow"})
				if err != nil {
					return NilValue(), err
				}
				return IntValue(int64(idx)), nil
			},
		},
	}, IntValue(10))
	if err != nil {
		t.Fatal(err)
	}
	s.SetGlobal("mylib", TableValue(lib))

	cl, err := s.LoadString("=aux_test", `
		assert(mylib.bump() == 11)
		assert(mylib.bump(4) == 15)
		assert(mylib.mode() == 0)
		assert(mylib.mode("slow") == 1)
		local ok, err = pcall(function() return mylib.mode("bad") end)
		assert(not ok, "expected CheckOption error")
		return err
	`, LoadModeText)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 {
		t.Fatalf("Call failed: res=%v err=%v", res, err)
	}
	gotErr := s.strOf(res[0])
	if !strings.Contains(gotErr, "aux_test:6: bad argument #1 to 'mode' (invalid option 'bad')") {
		t.Fatalf("FastFn CheckOption error = %q, want aux_test:6 + method/field name 'mode'", gotErr)
	}

	// 3. LoadReader / LoadFile (including directory read error without strerror suffix) / DumpTo.
	fnR, err := s.LoadReader("=from_reader", strings.NewReader("return 6 * 7"), LoadModeText)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.Call1(fnR); err != nil || v.intVal() != 42 {
		t.Fatalf("LoadReader result = (%v, %v), want 42", v, err)
	}
	var dumped bytes.Buffer
	if err := s.DumpTo(fnR, &dumped, true); err != nil {
		t.Fatal(err)
	}
	fnB, err := s.LoadBytes("=from_bin", dumped.Bytes(), LoadModeBinary)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.Call1(fnB); err != nil || v.intVal() != 42 {
		t.Fatalf("LoadBytes binary result = (%v, %v), want 42", v, err)
	}

	dir := t.TempDir()
	_, dirErr := s.LoadFile(dir, LoadModeAny)
	if dirErr == nil {
		t.Fatalf("LoadFile(dir) unexpectedly succeeded")
	}
	if runtime.GOOS != "windows" {
		if got := s.FormatError(dirErr); got != "cannot read "+dir {
			t.Fatalf("LoadFile(dir) = %q, want %q", got, "cannot read "+dir)
		}
	}
	missing := filepath.Join(dir, "does_not_exist.lua")
	_, missErr := s.LoadFile(missing, LoadModeAny)
	if missErr == nil || !strings.HasPrefix(s.FormatError(missErr), "cannot open "+missing+": ") {
		t.Fatalf("LoadFile(missing) = %q, want 'cannot open <path>: <reason>'", s.FormatError(missErr))
	}

	// 4. FileResult formatting (with and without filename).
	fr1, err := s.FileResult(false, &os.PathError{Op: "open", Path: "/tmp/x", Err: syscall.ENOENT}, "")
	if err != nil || len(fr1) != 3 || !fr1[0].IsNil() || strings.Contains(s.strOf(fr1[1]), "/tmp/x") {
		t.Fatalf("FileResult without fname = (%v, %v)", fr1, err)
	}
	fr2, err := s.fileResultNamed(false, errors.New("boom"), "")
	if err != nil || len(fr2) != 3 || s.strOf(fr2[1]) != ": boom" {
		t.Fatalf("fileResultNamed empty fname = (%v, %v), want ': boom'", fr2, err)
	}
}

func TestAuxlibCodexLayer3Regressions(t *testing.T) {
	// 1. table.concat preserves byte-based instruction/cancellation polling for both
	// large element values and large separators (even on a 1-element table).
	t.Run("table_concat_byte_cancel", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			src  string
		}{
			{
				name: "single_large_value",
				src:  `return table.concat({big})`,
			},
			{
				name: "large_separator",
				src:  `return table.concat({"a", "b"}, big)`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := NewState()
				defer s.Close()
				big, err := s.TryIntern(strings.Repeat("x", 4*1024*1024))
				if err != nil {
					t.Fatal(err)
				}
				s.SetGlobal("big", StringValue(big))
				cl, err := s.LoadString("="+tc.name, tc.src, LoadModeText)
				if err != nil {
					t.Fatal(err)
				}
				s.SetInstructionLimit(4096)
				_, err = s.Call(cl)
				if !errors.Is(err, ErrInstructionLimit) {
					t.Fatalf("table.concat (%s) err = %v, want ErrInstructionLimit", tc.name, err)
				}
			})
		}
	})

	// 2. State.Compare(CompareLE, a, b) matches Lua 5.5.1: NEVER falls back to __lt(b, a).
	t.Run("compare_le_no_lt_fallback", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		cl, err := s.LoadString("=cmp_setup", `
			lt_calls = 0
			le_calls = 0
			local mt_lt = { __lt = function(x, y) lt_calls = lt_calls + 1; return x.v < y.v end }
			local mt_le = { __le = function(x, y) le_calls = le_calls + 1; return x.v <= y.v end }
			a_lt = setmetatable({v = 1}, mt_lt)
			b_lt = setmetatable({v = 2}, mt_lt)
			a_le = setmetatable({v = 2}, mt_le)
			b_le = setmetatable({v = 2}, mt_le)
		`, LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
		aLT, bLT := s.GetGlobal("a_lt"), s.GetGlobal("b_lt")
		if _, err := s.Compare(CompareLE, aLT, bLT); err == nil || !strings.Contains(s.FormatError(err), "attempt to compare two table values") {
			t.Fatalf("Compare(CompareLE) with only __lt = %v, want comparison error", err)
		}
		if got := s.GetGlobal("lt_calls").intVal(); got != 0 {
			t.Fatalf("Compare(CompareLE) unexpectedly invoked __lt %d times", got)
		}
		okLT, err := s.Compare(CompareLT, aLT, bLT)
		if err != nil || !okLT || s.GetGlobal("lt_calls").intVal() != 1 {
			t.Fatalf("Compare(CompareLT) = (%v, %v, calls=%d), want (true, nil, 1)", okLT, err, s.GetGlobal("lt_calls").intVal())
		}
		okLE, err := s.Compare(CompareLE, s.GetGlobal("a_le"), s.GetGlobal("b_le"))
		if err != nil || !okLE || s.GetGlobal("le_calls").intVal() != 1 {
			t.Fatalf("Compare(CompareLE) with __le = (%v, %v, calls=%d), want (true, nil, 1)", okLE, err, s.GetGlobal("le_calls").intVal())
		}
	})

	// 3. State.Concat roots all pending operands across __concat metamethod calls and GC.
	t.Run("concat_roots_pending_operands", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		cl, err := s.LoadString("=concat_gc", `
			a_finalized = false
			b_finalized = false
			local mtA = {
				__gc = function() a_finalized = true end,
				__concat = function(x, y) return x.tag .. ":" .. tostring(y) end,
			}
			local mtB = {
				__gc = function() b_finalized = true end,
				__concat = function(x, y)
					-- Drop all Lua references to a and b and force full collection.
					a = nil
					b = nil
					c = nil
					collectgarbage("collect")
					collectgarbage("collect")
					return x.tag .. "+" .. y.tag
				end,
			}
			a = setmetatable({tag = "A"}, mtA)
			b = setmetatable({tag = "B"}, mtB)
			c = {tag = "C"}
			return a, b, c
		`, LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		vals, err := s.Call(cl)
		if err != nil || len(vals) != 3 {
			t.Fatalf("setup failed: vals=%v err=%v", vals, err)
		}
		res, err := s.Concat(vals[0], vals[1], vals[2])
		if err != nil {
			t.Fatalf("Concat failed: %v", err)
		}
		if got := s.strOf(res); got != "A:B+C" {
			t.Fatalf("Concat result = %q, want %q", got, "A:B+C")
		}
		if s.GetGlobal("a_finalized").IsTrue() {
			t.Fatalf("pending operand 'a' was prematurely finalized during b..c __concat")
		}
		// Now that Concat has returned and unpinned operands, GC can finalize them cleanly.
		s.CollectFull()
		s.CollectFull()
		if !s.GetGlobal("a_finalized").IsTrue() || !s.GetGlobal("b_finalized").IsTrue() {
			t.Fatalf("expected operands to be collectable after Concat returns (a=%v b=%v)",
				s.GetGlobal("a_finalized"), s.GetGlobal("b_finalized"))
		}
	})

	// 4. fastCallState isolates thread identity so a FastFn resuming another coroutine
	// at the exact same nframe does not hijack Where/ArgError inside the resumed coroutine.
	t.Run("fastcall_thread_isolation", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.SetGlobal("fast_resume", s.NativeValue(&NativeFunc{
			Name: "fast_resume",
			FastFn: func(st *State, args []Value) (Value, error) {
				co := st.asThread(args[0])
				res, _, err := st.Resume(co)
				if err != nil {
					return NilValue(), err
				}
				if len(res) > 0 {
					return res[0], nil
				}
				return NilValue(), nil
			},
		}))
		s.SetGlobal("bad_arg_fn", s.NativeValue(&NativeFunc{
			Name: "bad_arg_fn",
			Fn: func(st *State, args []Value) ([]Value, error) {
				return nil, st.ArgError(1, "boom")
			},
		}))
		// Main thread: cl (1) -> pcall (2) -> anon (3) -> fast_resume (unframed, fastCall.nframe == 3).
		// Coroutine co: body (1) -> inner (2) -> bad_arg_fn (3, co.nframe == 3).
		// Without thread identity checks, fastCall.nframe == co.nframe would misreport 'fast_resume'.
		cl, err := s.LoadString("=fast_iso", `
			local co = coroutine.create(function()
				local function inner()
					bad_arg_fn()
				end
				inner()
			end)
			local ok, err = pcall(function()
				return fast_resume(co)
			end)
			assert(not ok, "expected error from bad_arg_fn")
			return err
		`, LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil || len(res) != 1 {
			t.Fatalf("fast_iso call failed: res=%v err=%v", res, err)
		}
		got := s.strOf(res[0])
		if !strings.Contains(got, "bad argument #1 to 'bad_arg_fn' (boom)") {
			t.Fatalf("resumed coroutine ArgError = %q, want bad_arg_fn (not fast_resume)", got)
		}
	})

	// 5. NewLib pins collectable upvalues before TryNewTable so an emergency GC
	// triggered during library table allocation cannot sweep an unreferenced upvalue.
	t.Run("newlib_roots_upvalues_before_table_alloc", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		upTbl := s.NewTable(0, 2)
		upTbl.RawSetStr(s, s.Intern("tag"), StringValue(s.Intern("alive")))
		upVal := TableValue(upTbl)

		// Reject the very first allocation attempt in NewLib so checkMem triggers
		// emergency GC before retrying TryNewTable.
		rejectFirst := true
		s.SetAllocHook(func(delta, current int64) bool {
			if delta > 0 && rejectFirst {
				rejectFirst = false
				return false
			}
			return true
		})

		lib, err := s.NewLib([]FuncEntry{
			{
				Name: "get_tag",
				Func: func(st *State, _ []Value) ([]Value, error) {
					uv := st.ClosureUpvalue(1)
					if !uv.IsTable() {
						return nil, st.RaiseError("upvalue swept or corrupted")
					}
					v, err := st.Field(uv, "tag")
					if err != nil {
						return nil, err
					}
					return []Value{v}, nil
				},
			},
		}, upVal)
		s.SetAllocHook(nil)
		if err != nil {
			t.Fatalf("NewLib failed after emergency GC retry: %v", err)
		}
		if rejectFirst {
			t.Fatalf("expected AllocHook to trigger emergency GC during NewLib")
		}
		s.SetGlobal("gc_lib", TableValue(lib))
		s.CollectFull()

		cl, err := s.LoadString("=newlib_gc", `return gc_lib.get_tag()`, LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Call(cl)
		if err != nil || len(res) != 1 || s.strOf(res[0]) != "alive" {
			t.Fatalf("gc_lib.get_tag() = (%v, %v), want 'alive'", res, err)
		}
	})

	// 6. LoadBytes/LoadString/LoadReader/LoadFile classify errors per PUC-Rio Lua 5.5.1:
	// mode rejection, syntax errors, and malformed binary chunks -> *LuaError{Kind: ErrSyntax};
	// underlying reader errors -> ErrRun (or preserved *LuaError / uncatchable cancel);
	// file open/read failures -> ErrFile.
	t.Run("load_error_kinds_parity", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		assertKind := func(label string, err error, wantKind ErrorKind, wantSub string) {
			t.Helper()
			if err == nil {
				t.Fatalf("%s: expected error, got nil", label)
			}
			var le *LuaError
			if !errors.As(err, &le) {
				t.Fatalf("%s: expected *LuaError, got %T (%v)", label, err, err)
			}
			if le.ErrorKind() != wantKind {
				t.Fatalf("%s: ErrorKind = %v, want %v (msg=%q)", label, le.ErrorKind(), wantKind, le.Error())
			}
			if wantSub != "" && !strings.Contains(le.Error(), wantSub) {
				t.Fatalf("%s: Error() = %q, want substring %q", label, le.Error(), wantSub)
			}
		}

		// Mode rejections (text as "b", binary as "t")
		_, err := s.LoadString("=m1", "return 1", LoadModeBinary)
		assertKind("LoadString text-as-b", err, ErrSyntax, "attempt to load a text chunk (mode is 'b')")
		fn, err := s.LoadString("=ok", "return 1", LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		bin, err := s.Dump(fn, false)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.LoadBytes("=m2", bin, LoadModeText)
		assertKind("LoadBytes bin-as-t", err, ErrSyntax, "attempt to load a binary chunk (mode is 't')")

		// Syntax error and corrupted binary chunk
		_, err = s.LoadString("=syn", "local =", LoadModeText)
		assertKind("LoadString syntax", err, ErrSyntax, "syn:1:")
		_, err = s.LoadBytes("=badbin", []byte("\x1bLua\x55truncated"), LoadModeBinary)
		assertKind("LoadBytes badbin", err, ErrSyntax, "bad binary format")
		_, err = s.LoadBytes("=truncbin", bin[:len(bin)-3], LoadModeBinary)
		assertKind("LoadBytes truncbin", err, ErrSyntax, "truncated")

		// LoadFile syntax error -> ErrSyntax, missing file -> ErrFile
		badPath := filepath.Join(t.TempDir(), "bad.lua")
		if werr := os.WriteFile(badPath, []byte("function () end"), 0o600); werr != nil {
			t.Fatal(werr)
		}
		_, err = s.LoadFile(badPath, LoadModeAny)
		assertKind("LoadFile syntax", err, ErrSyntax, "bad.lua:1:")
		_, err = s.LoadFile(badPath+".missing", LoadModeAny)
		assertKind("LoadFile missing", err, ErrFile, "cannot open")

		// LoadReader underlying Go I/O error -> ErrRun; *LuaError preserved; cancel preserved.
		_, err = s.LoadReader("=ioerr", errReader{err: errors.New("disk read fail")}, LoadModeAny)
		assertKind("LoadReader io err", err, ErrRun, "disk read fail")

		customErr := s.newLoadLuaError("mem boom", ErrMem)
		_, err = s.LoadReader("=memerr", errReader{err: customErr}, LoadModeAny)
		assertKind("LoadReader LuaError", err, ErrMem, "mem boom")

		_, err = s.LoadReader("=cancelerr", errReader{err: context.Canceled}, LoadModeAny)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LoadReader cancel err = %v, want context.Canceled", err)
		}
	})

	// 7. RequireLib matches PUC-Rio lauxlib.c:luaL_requiref:
	// - honors __index/__newindex on _LOADED and _G;
	// - stores and returns nil/false verbatim (does NOT coerce falsy returns to true);
	// - roots loader.upvals before GetSubTable triggers emergency GC.
	t.Run("requirelib_luaL_requiref_parity", func(t *testing.T) {
		s := NewState()
		defer s.Close()

		// Verbatim nil and false returns.
		vNil, err := s.RequireLib("r_nil", &NativeFunc{
			Name: "r_nil",
			Fn:   func(*State, []Value) ([]Value, error) { return nil, nil },
		}, true)
		if err != nil || !vNil.IsNil() || !s.GetGlobal("r_nil").IsNil() {
			t.Fatalf("RequireLib nil = (%v, %v, global=%v), want nil", vNil, err, s.GetGlobal("r_nil"))
		}
		vFalse, err := s.RequireLib("r_false", &NativeFunc{
			Name: "r_false",
			Fn:   func(*State, []Value) ([]Value, error) { return []Value{FalseValue()}, nil },
		}, true)
		if err != nil || !vFalse.IsFalse() || !s.GetGlobal("r_false").IsFalse() {
			t.Fatalf("RequireLib false = (%v, %v, global=%v), want false", vFalse, err, s.GetGlobal("r_false"))
		}

		// Metamethods on _LOADED and _G.
		cl, err := s.LoadString("=req_meta", `
			loaded_gets, loaded_sets, g_sets = 0, 0, 0
			setmetatable(package.loaded, {
				__index = function(t, k) loaded_gets = loaded_gets + 1; return rawget(t, k) end,
				__newindex = function(t, k, v) loaded_sets = loaded_sets + 1; rawset(t, k, v) end,
			})
			setmetatable(_G, {
				__newindex = function(t, k, v) g_sets = g_sets + 1; rawset(t, k, v) end,
			})
		`, LoadModeText)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(cl); err != nil {
			t.Fatal(err)
		}
		vMod, err := s.RequireLib("meta_mod", &NativeFunc{
			Name: "meta_mod",
			Fn:   func(*State, []Value) ([]Value, error) { return []Value{IntValue(77)}, nil },
		}, true)
		if err != nil || vMod.intVal() != 77 {
			t.Fatalf("RequireLib meta_mod = (%v, %v)", vMod, err)
		}
		if s.GetGlobal("loaded_gets").intVal() != 1 || s.GetGlobal("loaded_sets").intVal() != 1 || s.GetGlobal("g_sets").intVal() != 1 {
			t.Fatalf("expected metamethods invoked (gets=%d sets=%d gsets=%d)",
				s.GetGlobal("loaded_gets").intVal(), s.GetGlobal("loaded_sets").intVal(), s.GetGlobal("g_sets").intVal())
		}

		// Pre-root loader.upvals before GetSubTable allocates _LOADED under emergency GC.
		s2 := NewStateWithLibs(LibNone, false)
		defer s2.Close()
		upTbl := s2.NewTable(0, 2)
		upTbl.RawSetStr(s2, s2.Intern("k"), StringValue(s2.Intern("rooted")))
		rejectFirst := true
		s2.SetAllocHook(func(delta, current int64) bool {
			if delta > 0 && rejectFirst {
				rejectFirst = false
				return false
			}
			return true
		})
		res, err := s2.RequireLib("uv_mod", &NativeFunc{
			Name:        "uv_mod",
			NumUpvals:   1,
			Collectable: true,
			upvals:      []Value{TableValue(upTbl)},
			Fn: func(st *State, _ []Value) ([]Value, error) {
				uv := st.ClosureUpvalue(1)
				if !uv.IsTable() {
					return nil, st.RaiseError("upvalue swept")
				}
				v, err := st.Field(uv, "k")
				if err != nil {
					return nil, err
				}
				return []Value{v}, nil
			},
		}, false)
		s2.SetAllocHook(nil)
		if err != nil || rejectFirst || s2.strOf(res) != "rooted" {
			t.Fatalf("RequireLib upval rooting = (res=%v err=%v rejectFirst=%v)", res, err, rejectFirst)
		}
	})

	// 8. Buffer.AddGSub / State.GSub polls cancellation while consuming input even
	// when repl == "" emits zero bytes.
	t.Run("gsub_empty_repl_cancel", func(t *testing.T) {
		s := NewState()
		defer s.Close()
		s.SetInstructionLimit(4096)
		_, err := s.GSub(strings.Repeat("a", 4<<20), "a", "")
		if !errors.Is(err, ErrInstructionLimit) {
			t.Fatalf("GSub(4MiB, 'a', '') err = %v, want ErrInstructionLimit", err)
		}
	})

	// 9. LoadFile("") (stdin) classifies mid-stream I/O failures as ErrFile
	// ("cannot read stdin") for both text and binary chunks without double-buffering.
	t.Run("loadfile_stdin_midstream_read_error", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			first []byte
		}{
			{name: "text", first: []byte("local x = 1\n")},
			{name: "binary", first: []byte("\x1bLua\x55\x00\x19\x93\r\n\x1a\n")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := NewState()
				defer s.Close()
				lf, ok := s.asLuaFile(s.stdinInput)
				if !ok {
					t.Fatalf("missing stdin luaFile")
				}
				lf.r = bufio.NewReaderSize(&chunkThenErrReader{
					first: tc.first,
					err:   errors.New("stdin I/O boom"),
				}, 64)
				_, err := s.LoadFile("", LoadModeAny)
				var le *LuaError
				if !errors.As(err, &le) || le.ErrorKind() != ErrFile || le.Error() != "cannot read stdin" {
					t.Fatalf("LoadFile('') %s mid-stream err = (%T %v, kind=%v), want ErrFile 'cannot read stdin'",
						tc.name, err, err, errKindOf(err))
				}
			})
		}
	})
}

type chunkThenErrReader struct {
	first []byte
	done  bool
	err   error
}

func (r *chunkThenErrReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		n := copy(p, r.first)
		return n, nil
	}
	return 0, r.err
}

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) {
	return 0, e.err
}
