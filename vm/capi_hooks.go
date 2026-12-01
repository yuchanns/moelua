package vm

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
)

// Lua 5.5.1 C API arithmetic operation constants (lua.h: LUA_OP*).
const (
	OpAdd  = 0
	OpSub  = 1
	OpMul  = 2
	OpMod  = 3
	OpPow  = 4
	OpDiv  = 5
	OpIDiv = 6
	OpBAnd = 7
	OpBOr  = 8
	OpBXor = 9
	OpShl  = 10
	OpShr  = 11
	OpUnm  = 12
	OpBNot = 13
)

// Lua 5.5.1 C API garbage collector constants (lua.h: LUA_GC*).
const (
	GCStop      = 0
	GCRestart   = 1
	GCCollect   = 2
	GCCount     = 3
	GCCountB    = 4
	GCStep      = 5
	GCIsRunning = 6
	GCGen       = 7
	GCInc       = 8
	GCParam     = 9
)

// SetExtraRootMarker installs an optional GC root-marking callback invoked during
// every Arena GC mark phase (used by contrib/cext to keep active C stack frames rooted
// with zero per-push allocations). Passing nil clears the callback.
func (s *State) SetExtraRootMarker(fn func(mark func(Value))) {
	s.extraRootMarker = fn
}

// SetExtraThreadHooks installs optional per-thread GC traverse and sweep callbacks
// (used by contrib/cext so a coroutine's persistent C base frame is traced only while
// the coroutine itself is reachable and released immediately when the coroutine is swept).
func (s *State) SetExtraThreadHooks(mark func(th *Thread, mark func(Value)), free func(th *Thread)) {
	s.extraThreadMarker = mark
	s.extraThreadFree = free
}

// SetThreadCreateHook installs an optional callback invoked whenever a new coroutine Thread
// is created (used by contrib/cext to snapshot the main thread's LUA_EXTRASPACE at creation time).
func (s *State) SetThreadCreateHook(fn func(th *Thread)) {
	s.extraThreadCreate = fn
}

// SetCoroEntryHook installs an optional hook (used by contrib/cext) that exposes an
// initial entry function pushed onto an external C-API thread stack (e.g. via lua_xmove)
// to coroutine.status / State.Resume when the VM stack is still empty.
func (s *State) SetCoroEntryHook(fn func(th *Thread, consume bool) (Value, bool)) {
	s.coroEntryHook = fn
}

// SetWarnHook installs an optional warning handler (used by contrib/cext lua_setwarnf)
// that receives all Lua warn() calls, __gc warnings, and C lua_warning() emissions.
// Passing nil restores default stderr warning behavior.
func (s *State) SetWarnHook(fn func(msg string, tocont bool)) {
	s.warnHook = fn
}

// DispatchWarning routes a C lua_warning(L, msg, tocont) piece through the active
// warning hook when set, or through State's default warning pipeline otherwise.
func (s *State) DispatchWarning(msg string, tocont bool, warnBuf *string) {
	if s.warnHook != nil {
		s.warnHook(msg, tocont)
		return
	}
	if *warnBuf == "" && !tocont && strings.HasPrefix(msg, "@") {
		if msg == "@on" {
			s.SetWarnings(true)
		} else if msg == "@off" {
			s.SetWarnings(false)
		}
		return
	}
	*warnBuf += msg
	if !tocont {
		s.EmitWarning(*warnBuf)
		*warnBuf = ""
	}
}

// AddCloseHook registers a cleanup function invoked in LIFO order when State.Close()
// finishes running all __gc finalizers and closing open files.
func (s *State) AddCloseHook(fn func()) {
	if fn != nil {
		s.closeHooks = append(s.closeHooks, fn)
	}
}

// ChargeExtraMem enforces the State's memory limit for external C-heap allocations
// (triggering emergency GC if needed), adds delta to MemoryUsage, and records GC debt.
func (s *State) ChargeExtraMem(delta int64) error {
	if delta <= 0 {
		return nil
	}
	if err := s.checkMem(delta); err != nil {
		return err
	}
	s.extraMemBytes += delta
	if s.collector != nil {
		s.collector.AddDebt(delta)
	}
	return nil
}

// ReleaseExtraMem subtracts delta from the State's extra-memory accounting when an
// external allocation is freed synchronously on the State's goroutine.
func (s *State) ReleaseExtraMem(delta int64) {
	s.subExtraMem(delta)
}

// HasMemoryLimit reports whether this State has an active per-State memory budget.
func (s *State) HasMemoryLimit() bool {
	return s.memLimit > 0
}

// MainThread returns this State's main Lua thread.
func (s *State) MainThread() *Thread { return s.mainThread() }

// CurrentThread returns the currently executing Lua thread (main thread or active coroutine).
func (s *State) CurrentThread() *Thread { return s.cur() }

// IsYieldable reports whether the currently executing Lua thread can yield (lua_isyieldable).
func (s *State) IsYieldable() bool {
	if th := s.cur(); th != nil {
		return th.IsYieldable()
	}
	return false
}

// ThreadHasError reports whether th terminated with an uncaught error.
func (s *State) ThreadHasError(th *Thread) bool {
	return s.ThreadErrorStatus(th) != 0
}

// ThreadErrorStatus returns the Lua 5.5 error status code (2=LUA_ERRRUN, 4=LUA_ERRMEM,
// 5=LUA_ERRERR) if th terminated with an uncaught error, or 0 otherwise.
func (s *State) ThreadErrorStatus(th *Thread) int {
	if th == nil || th.status != ThreadDead {
		return 0
	}
	if th.errStatus != 0 {
		return int(th.errStatus)
	}
	if !th.errObj.IsNil() {
		return 2
	}
	return 0
}

// ResetThread closes all pending <close> variables on co (matching lua_closethread /
// lua_resetthread) and resets co to a clean, empty, resumable ThreadOK state.
// It reports whether co was actually reset (false when co is nil, foreign, running, or normal).
func (s *State) ResetThread(co *Thread) (bool, error) {
	if co == nil || !s.ownsThread(co) {
		return false, s.CloseThread(co)
	}
	if s.isMainThread(co) && s.nCcalls == 0 && (co.status == ThreadDead || co.status == ThreadSuspended || (co.status == ThreadOK && co.nframe == 0)) {
		err := s.closeSuspendedOrDeadThread(co)
		if co.status == ThreadDead && !isUncatchableErr(err) {
			co.status = ThreadOK
			co.errObj = NilValue()
			co.errStatus = 0
			co.hookYielded = false
		}
		return true, err
	}
	switch co.StatusString(s) {
	case "dead", "suspended":
		err := s.CloseThread(co)
		if co.status == ThreadDead && !isUncatchableErr(err) {
			co.status = ThreadOK
			co.errObj = NilValue()
			co.errStatus = 0
			co.hookYielded = false
		}
		return true, err
	default:
		return false, s.CloseThread(co)
	}
}

// CallOnThread invokes fn(args...) on th (switching s.cur() for the duration of the call
// when th != nil && th != s.cur(), so coroutine.running(), hooks, and nested C callbacks
// observe th while keeping the caller thread rooted across GC).
func (s *State) CallOnThread(th *Thread, fn Value, args ...Value) ([]Value, error) {
	cur := s.cur()
	if th == nil || th == cur {
		return s.callOnThread(cur, fn, args)
	}
	if !s.ownsThread(th) {
		return nil, fmt.Errorf("cannot call on thread belonging to another State")
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	var prevStatus ThreadStatus
	if cur != nil {
		s.PinTemp(ThreadValue(cur))
		prevStatus = cur.status
		cur.status = ThreadNormal
	}
	s.setCur(th)
	defer func() {
		s.setCur(cur)
		if cur != nil {
			cur.status = prevStatus
		}
	}()
	return s.callOnThread(th, fn, args)
}

// CallProtectedOnThread invokes fn(args...) in protected mode on th with message handler msgh,
// keeping the caller thread rooted across GC.
func (s *State) CallProtectedOnThread(th *Thread, fn Value, msgh Value, args ...Value) ([]Value, Value, bool, error) {
	res, errObj, status, abortErr := s.CallProtectedStatusOnThread(th, fn, msgh, !msgh.IsNil(), args...)
	return res, errObj, status == 0 && abortErr == nil, abortErr
}

// CallProtectedStatusOnThread invokes fn(args...) in protected mode on th with message handler
// msgh (when hasMsgh is true) and returns the exact Lua 5.5 status code (0=LUA_OK, 2=LUA_ERRRUN,
// 4=LUA_ERRMEM, 5=LUA_ERRERR).
func (s *State) CallProtectedStatusOnThread(th *Thread, fn Value, msgh Value, hasMsgh bool, args ...Value) ([]Value, Value, int, error) {
	cur := s.cur()
	if th == nil || th == cur {
		return s.callProtectedModeStatus(fn, msgh, hasMsgh, args, true, NilValue())
	}
	if !s.ownsThread(th) {
		return nil, NilValue(), 2, fmt.Errorf("cannot call on thread belonging to another State")
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	var prevStatus ThreadStatus
	if cur != nil {
		s.PinTemp(ThreadValue(cur))
		prevStatus = cur.status
		cur.status = ThreadNormal
	}
	s.setCur(th)
	defer func() {
		s.setCur(cur)
		if cur != nil {
			cur.status = prevStatus
		}
	}()
	return s.callProtectedModeStatus(fn, msgh, hasMsgh, args, true, NilValue())
}

// RunOnThread executes fn while s.CurrentThread() is switched to th (keeping the
// previous thread rooted across GC). Used by metamethod-capable C API operations.
func (s *State) RunOnThread(th *Thread, fn func()) {
	cur := s.cur()
	if th == nil || th == cur || !s.ownsThread(th) {
		fn()
		return
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	var prevStatus ThreadStatus
	if cur != nil {
		s.PinTemp(ThreadValue(cur))
		prevStatus = cur.status
		cur.status = ThreadNormal
	}
	s.setCur(th)
	defer func() {
		s.setCur(cur)
		if cur != nil {
			cur.status = prevStatus
		}
	}()
	fn()
}

// NewEmptyThread creates a fresh suspended Lua coroutine without an initial entry function
// (matching PUC-Rio lua_newthread). Use ResumeWithFunc on the first resume.
func (s *State) NewEmptyThread() (*Thread, error) {
	if err := s.checkPreallocMemWithRoots(threadInitMemBytes(128, defaultFrameCap), NilValue(), NilValue(), NilValue()); err != nil {
		return nil, err
	}
	co, err := s.newThread(128, defaultFrameCap)
	if err != nil {
		return nil, s.memError()
	}
	return co, nil
}

// ResumeWithFunc sets fn as the entry function of a freshly created empty coroutine (when
// co.top == 0 and co.nframe == 0 and co.status == ThreadOK) and resumes it with args.
// For already-started/suspended coroutines, fn is ignored and args are passed directly.
func (s *State) ResumeWithFunc(co *Thread, fn Value, args ...Value) ([]Value, bool, error) {
	if co == nil {
		return nil, false, fmt.Errorf("cannot resume nil thread")
	}
	if !s.ownsThread(co) {
		return nil, false, fmt.Errorf("cannot resume thread belonging to another State")
	}
	if co.status == ThreadOK && co.nframe == 0 && co.top == 0 {
		if !fn.IsFunction() {
			return nil, false, fmt.Errorf("attempt to call a %s value", s.objTypeName(fn))
		}
		co.stackSlice(s.arena)[0] = fn
		co.top = 1
	}
	return s.Resume(co, args...)
}

// IsUncatchableError reports whether err is a host-level cancellation or instruction-limit
// error that must not be caught by Lua pcall/xpcall.
func IsUncatchableError(err error) bool {
	return isUncatchableErr(err)
}

// IsMemoryError reports whether err represents a genuine Lua memory-allocation failure (LUA_ERRMEM).
func IsMemoryError(err error) bool {
	return isMemError(err)
}

// MemError returns a typed Lua memory-allocation error (LUA_ERRMEM) without
// charging additional memory budget.
func (s *State) MemError() error {
	return s.memError()
}

// MemErrorValue returns the pre-interned "not enough memory" error string Value
// without charging additional memory budget.
func (s *State) MemErrorValue() Value {
	return s.memError().Val
}

// OpenStdLib constructs and returns the Lua 5.5 standard library table for a single
// LibMask bit (matching luaopen_base .. luaopen_utf8), independent of _G or openedLibs.
func (s *State) OpenStdLib(mask LibMask) (Value, error) {
	var tbl *Table
	switch mask {
	case LibBase, LibBase | LibBaseFile:
		s.initBaseLib()
		if err := s.ConsumeMemErr(); err != nil {
			return NilValue(), err
		}
		s.initBaseFileLib()
		if err := s.ConsumeMemErr(); err != nil {
			return NilValue(), err
		}
		s.openedLibs |= LibBase | LibBaseFile
		return TableValue(s.GlobalEnv()), nil
	case LibPackage:
		tbl = s.initPackageLibWithMode(true, false)
		if err := s.ConsumeMemErr(); err != nil {
			return NilValue(), err
		}
		if tbl == nil {
			return NilValue(), s.memError()
		}
		s.openedLibs = (s.openedLibs &^ LibPackageSafe) | LibPackage
		if (!s.intern.bootstrapping || s.applyEnvInSetup) && !s.isNoEnv() {
			s.applyPackageEnv()
			if err := s.ConsumeMemErr(); err != nil {
				return NilValue(), err
			}
		}
		return TableValue(tbl), nil
	case LibCoroutine:
		tbl = s.initCoroLib()
	case LibDebug:
		tbl = s.initDebugLib()
	case LibIO:
		tbl = s.initIOLib()
	case LibMath:
		tbl = s.initMathLib()
	case LibOS:
		tbl = s.initOSLib()
	case LibString:
		tbl = s.initStringLib()
	case LibTable:
		tbl = s.initTableLib()
	case LibUTF8:
		tbl = s.initUTF8Lib()
	default:
		return NilValue(), fmt.Errorf("unknown standard library mask %#x", uint32(mask))
	}
	if err := s.ConsumeMemErr(); err != nil {
		return NilValue(), err
	}
	if tbl == nil {
		return NilValue(), s.memError()
	}
	s.openedLibs |= mask
	return TableValue(tbl), nil
}

// MaybeGCStep runs one automatic incremental or generational GC step when collector
// pacing debt has reached the threshold (matching PUC-Rio luaC_checkGC in lapi.c).
// Callers must ensure newly allocated values are rooted before calling MaybeGCStep.
func (s *State) MaybeGCStep() error {
	if !s.gcNeedsCheck() {
		return nil
	}
	liveTop := 0
	if th := s.cur(); th != nil {
		liveTop = th.top
	}
	s.gcCheckStep(liveTop)
	return s.abortErr
}

// LightUDAddrValue creates a Lua light userdata Value holding an opaque non-Go address.
func LightUDAddrValue(addr uintptr) Value {
	return Value{bits: uint64(addr), tag: tagLightUD}
}

// ObjectID returns a stable non-zero identity token for collectable/native/thread/table
// Lua objects within this State (used by lua_topointer). Returns 0 for primitives.
func (s *State) ObjectID(v Value) uintptr {
	switch {
	case v.IsLightUD():
		return v.LightUDAddr()
	case v.IsStaticNative():
		return uintptr(v.bits) | (1 << 40)
	case v.IsFrozenString(), v.IsGCObject():
		return uintptr(v.Ref()) | (uintptr(v.tag) << 32)
	default:
		return 0
	}
}

// LookupMetamethod returns raw metamethod tm on v's metatable, or NilValue() if absent.
func (s *State) LookupMetamethod(v Value, tm TM) Value {
	return s.getTMByObj(v, tm)
}

// TryAllocNativeWithUpvals allocates a dynamic native closure carrying upvals traced by
// Lua's Arena GC (matching PUC-Rio lua_pushcclosure).
func (s *State) TryAllocNativeWithUpvals(nf *NativeFunc, upvals []Value) (Value, error) {
	if nf == nil {
		return NilValue(), nil
	}
	if len(upvals) > 255 {
		return NilValue(), fmt.Errorf("too many upvalues")
	}
	if len(upvals) > 0 {
		mark := s.PinTempMark()
		defer s.UnpinTemp(mark)
		for _, uv := range upvals {
			s.PinTemp(uv)
		}
		cp := *nf
		cp.NumUpvals = uint8(len(upvals))
		cp.upvals = upvals
		nf = &cp
	}
	if s.memLimit > 0 {
		if err := s.checkMem(int64(unsafe.Sizeof(ArenaNative{})) + int64(len(nf.upvals))*16); err != nil {
			return NilValue(), err
		}
	}
	return s.allocArenaNative(nf)
}

// NativeUpvalueCount returns the number of upvalues on a native function/closure Value.
func (s *State) NativeUpvalueCount(fn Value) int {
	return s.nativeUpvalCount(fn)
}

// GetNativeUpvalue retrieves the 1-based upvalue idx on a dynamic native closure Value.
func (s *State) GetNativeUpvalue(fn Value, idx int) (Value, bool) {
	if idx < 1 {
		return NilValue(), false
	}
	return s.nativeUpvalGet(fn, idx-1)
}

// SetNativeUpvalue updates the 1-based upvalue idx on a dynamic native closure Value
// (maintaining Lua's tri-color GC write barrier).
func (s *State) SetNativeUpvalue(fn Value, idx int, val Value) bool {
	if idx < 1 {
		return false
	}
	return s.nativeUpvalSet(fn, idx-1, val)
}

// ClosureProto returns the underlying *bytecode.Proto for a Lua closure Value, or nil.
func (s *State) ClosureProto(fn Value) *bytecode.Proto {
	if !fn.IsClosure() {
		return nil
	}
	return s.boundProtoOf(s.asClosure(fn)).proto
}

// GetUpvalue implements lua_getupvalue for both Lua closures and C closures (1-based idx).
func (s *State) GetUpvalue(fn Value, idx int) (string, Value, bool) {
	if !fn.IsFunction() || idx < 1 {
		return "", NilValue(), false
	}
	if fn.IsNative() {
		if idx <= s.nativeUpvalCount(fn) {
			val, _ := s.nativeUpvalGet(fn, idx-1)
			return "", val, true
		}
		return "", NilValue(), false
	}
	cl := s.asClosure(fn)
	if idx > s.closureUpvalCount(cl) {
		return "", NilValue(), false
	}
	p := s.boundProtoOf(cl).proto
	name := ""
	if idx-1 < len(p.Upvalues) {
		name = p.Upvalues[idx-1].Name
	}
	if name == "" {
		name = "(no name)"
	}
	return name, s.closureUpval(cl, idx-1).Get(s), true
}

// SetUpvalue implements lua_setupvalue for both Lua closures and C closures (1-based idx).
func (s *State) SetUpvalue(fn Value, idx int, val Value) (string, bool) {
	if !fn.IsFunction() || idx < 1 {
		return "", false
	}
	if fn.IsNative() {
		if idx <= s.nativeUpvalCount(fn) {
			s.nativeUpvalSet(fn, idx-1, val)
			return "", true
		}
		return "", false
	}
	cl := s.asClosure(fn)
	if idx > s.closureUpvalCount(cl) {
		return "", false
	}
	s.closureUpval(cl, idx-1).Set(s, val)
	s.protoEpoch++
	p := s.boundProtoOf(cl).proto
	name := ""
	if idx-1 < len(p.Upvalues) {
		name = p.Upvalues[idx-1].Name
	}
	if name == "" {
		name = "(no name)"
	}
	return name, true
}

// UpvalueID returns the unique identity token for 1-based upvalue idx on fn, or 0 if invalid.
func (s *State) UpvalueID(fn Value, idx int) uint64 {
	if !fn.IsFunction() || idx < 1 {
		return 0
	}
	if fn.IsNative() {
		if idx > s.nativeUpvalCount(fn) {
			return 0
		}
		return s.nativeUpvalID(fn, idx-1)
	}
	cl := s.asClosure(fn)
	if idx > s.closureUpvalCount(cl) {
		return 0
	}
	return s.closureUpval(cl, idx-1).tokenID()
}

// UpvalueJoin makes the n1-th upvalue of Lua closure f1 refer to the n2-th upvalue of f2.
func (s *State) UpvalueJoin(f1 Value, n1 int, f2 Value, n2 int) error {
	if !f1.IsClosure() || !f2.IsClosure() {
		return fmt.Errorf("Lua function expected")
	}
	c1, c2 := s.asClosure(f1), s.asClosure(f2)
	if n1 < 1 || n1 > s.closureUpvalCount(c1) || n2 < 1 || n2 > s.closureUpvalCount(c2) {
		return fmt.Errorf("invalid upvalue index")
	}
	s.setClosureUpval(c1, n1-1, s.closureUpval(c2, n2-1))
	s.protoEpoch++
	return nil
}

// TableGet evaluates obj[key] honoring __index metamethods (matching lua_gettable).
func (s *State) TableGet(obj, key Value) (Value, error) {
	if obj.IsTable() {
		t := s.asTable(obj)
		if err := s.ensureLookupKeyHash(t, key); err != nil {
			return NilValue(), err
		}
		v := t.RawGet(s, key)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	return s.finishGet(obj, key)
}

// TableGetStr evaluates obj[key] honoring __index metamethods (matching lua_getfield).
func (s *State) TableGetStr(obj Value, key string) (Value, error) {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(obj)
	ls, err := s.TryIntern(key)
	if err != nil {
		return NilValue(), err
	}
	s.PinTemp(StringValue(ls))
	return s.tableGetStrAny(obj, ls)
}

// TableSet evaluates obj[key] = val honoring __newindex metamethods (matching lua_settable).
func (s *State) TableSet(obj, key, val Value) error {
	if obj.IsTable() {
		t := s.asTable(obj)
		if err := s.ensureLookupKeyHash(t, key); err != nil {
			return err
		}
		if !t.RawGet(s, key).IsNil() || !t.hasMeta() || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
			if err := t.RawSet(s, key, val); err != nil {
				return err
			}
			return s.ConsumeMemErr()
		}
	}
	cur := obj
	for loop := range 2000 {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			if loop > 0 {
				if err := s.ensureLookupKeyHash(t, key); err != nil {
					return err
				}
				if !t.RawGet(s, key).IsNil() {
					if err := t.RawSet(s, key, val); err != nil {
						return err
					}
					return s.ConsumeMemErr()
				}
			}
			tm = s.getTM(t.Metatable(s), TMNewIndex)
			if tm.IsNil() {
				if err := t.RawSet(s, key, val); err != nil {
					return err
				}
				return s.ConsumeMemErr()
			}
		} else {
			tm = s.getTMByObj(cur, TMNewIndex)
			if tm.IsNil() {
				return fmt.Errorf("attempt to index a %s value", s.objTypeName(cur))
			}
		}
		if tm.IsFunction() {
			_, err := s.Call(tm, cur, key, val)
			return err
		}
		cur = tm
	}
	return fmt.Errorf("'__newindex' chain too long; possible loop")
}

// TableSetStr evaluates obj[key] = val honoring __newindex metamethods (matching lua_setfield).
func (s *State) TableSetStr(obj Value, key string, val Value) error {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(obj)
	s.PinTemp(val)
	ls, err := s.TryIntern(key)
	if err != nil {
		return err
	}
	s.PinTemp(StringValue(ls))
	return s.tableSetStr(obj, ls, val)
}

// TableSetInt evaluates obj[idx] = val honoring __newindex metamethods (matching lua_seti).
func (s *State) TableSetInt(obj Value, idx int64, val Value) error {
	return s.tableSetInt(obj, idx, val)
}

// ValueLen evaluates #v honoring __len metamethods and returning the raw result Value
// (matching PUC-Rio lua_len, which does not coerce __len's result to an integer).
func (s *State) ValueLen(v Value) (Value, error) {
	if v.IsString() {
		return IntValue(int64(s.asString(v).Len)), nil
	}
	if v.IsTable() {
		t := s.asTable(v)
		if t.hasMeta() {
			if tm := s.getTM(t.Metatable(s), TMLen); !tm.IsNil() {
				return s.Call1(tm, v, v)
			}
		}
		return IntValue(t.Len(s)), nil
	}
	if tm := s.getTMByObj(v, TMLen); !tm.IsNil() {
		return s.Call1(tm, v, v)
	}
	return NilValue(), fmt.Errorf("attempt to get length of a %s value", s.objTypeName(v))
}

// Equal evaluates a == b honoring __eq metamethods (matching lua_compare LUA_OPEQ).
func (s *State) Equal(a, b Value) (bool, error) {
	return s.equalValues(a, b)
}

// LessThan evaluates a < b honoring __lt metamethods (matching lua_compare LUA_OPLT).
func (s *State) LessThan(a, b Value) (bool, error) {
	return s.lessThan(a, b)
}

// LessEqual evaluates a <= b honoring __le / __lt metamethods (matching lua_compare LUA_OPLE).
func (s *State) LessEqual(a, b Value) (bool, error) {
	if a.IsString() && b.IsString() {
		cmp, err := s.compareStrings(s.asString(a), s.asString(b))
		if err != nil {
			return false, err
		}
		return cmp <= 0, nil
	}
	if BothInt(a, b) {
		return a.Int() <= b.Int(), nil
	}
	if BothFloat(a, b) {
		return a.Float() <= b.Float(), nil
	}
	if a.IsInt() && b.IsFloat() {
		return LEIntFloat(a.Int(), b.Float()), nil
	}
	if a.IsFloat() && b.IsInt() {
		return LEFloatInt(a.Float(), b.Int()), nil
	}
	tm := s.getTMByObj(a, TMLe)
	if tm.IsNil() {
		tm = s.getTMByObj(b, TMLe)
	}
	if !tm.IsNil() {
		res, err := s.Call1(tm, a, b)
		if err != nil {
			return false, err
		}
		return !res.IsFalsy(), nil
	}
	tm = s.getTMByObj(a, TMLt)
	if tm.IsNil() {
		tm = s.getTMByObj(b, TMLt)
	}
	if !tm.IsNil() {
		res, err := s.Call1(tm, b, a)
		if err != nil {
			return false, err
		}
		return res.IsFalsy(), nil
	}
	return false, s.compareError(a, b)
}

// Arith evaluates a Lua 5.5 arithmetic or bitwise operation (OpAdd..OpBNot) with full metamethods.
func (s *State) Arith(op int, a, b Value) (Value, error) {
	switch op {
	case OpAdd:
		if BothInt(a, b) {
			return IntValue(a.Int() + b.Int()), nil
		}
		if a.IsNumber() && b.IsNumber() {
			return FloatValue(a.NumFloat() + b.NumFloat()), nil
		}
		return s.callBinArithTM(TMAdd, a, b)
	case OpSub:
		if BothInt(a, b) {
			return IntValue(a.Int() - b.Int()), nil
		}
		if a.IsNumber() && b.IsNumber() {
			return FloatValue(a.NumFloat() - b.NumFloat()), nil
		}
		return s.callBinArithTM(TMSub, a, b)
	case OpMul:
		if BothInt(a, b) {
			return IntValue(a.Int() * b.Int()), nil
		}
		if a.IsNumber() && b.IsNumber() {
			return FloatValue(a.NumFloat() * b.NumFloat()), nil
		}
		return s.callBinArithTM(TMMul, a, b)
	case OpMod:
		if BothInt(a, b) {
			r, err := IntMod(a.Int(), b.Int())
			if err != nil {
				return NilValue(), err
			}
			return IntValue(r), nil
		}
		if a.IsNumber() && b.IsNumber() {
			return FloatValue(FloatMod(a.NumFloat(), b.NumFloat())), nil
		}
		return s.callBinArithTM(TMMod, a, b)
	case OpPow:
		if a.IsNumber() && b.IsNumber() {
			return FloatValue(math.Pow(a.NumFloat(), b.NumFloat())), nil
		}
		return s.callBinArithTM(TMPow, a, b)
	case OpDiv:
		if a.IsNumber() && b.IsNumber() {
			return FloatValue(a.NumFloat() / b.NumFloat()), nil
		}
		return s.callBinArithTM(TMDiv, a, b)
	case OpIDiv:
		if BothInt(a, b) {
			r, err := IntDiv(a.Int(), b.Int())
			if err != nil {
				return NilValue(), err
			}
			return IntValue(r), nil
		}
		if a.IsNumber() && b.IsNumber() {
			return FloatValue(math.Floor(a.NumFloat() / b.NumFloat())), nil
		}
		return s.callBinArithTM(TMIDiv, a, b)
	case OpBAnd, OpBOr, OpBXor, OpShl, OpShr:
		ia, oka := a.ToInt()
		ib, okb := b.ToInt()
		if oka && okb {
			switch op {
			case OpBAnd:
				return IntValue(ia & ib), nil
			case OpBOr:
				return IntValue(ia | ib), nil
			case OpBXor:
				return IntValue(ia ^ ib), nil
			case OpShl:
				return IntValue(ShiftLeft(ia, ib)), nil
			case OpShr:
				return IntValue(ShiftRight(ia, ib)), nil
			}
		}
		tm := TMBand + TM(op-OpBAnd)
		return s.callBinBitTM(tm, a, b, oka)
	case OpUnm:
		if a.IsInt() {
			return IntValue(-a.Int()), nil
		}
		if a.IsFloat() {
			return FloatValue(-a.Float()), nil
		}
		if tm := s.getTMByObj(a, TMUnm); !tm.IsNil() {
			return s.Call1(tm, a, a)
		}
		return NilValue(), fmt.Errorf("attempt to perform arithmetic on a %s value", s.objTypeName(a))
	case OpBNot:
		if ia, ok := a.ToInt(); ok {
			return IntValue(^ia), nil
		}
		if tm := s.getTMByObj(a, TMBnot); !tm.IsNil() {
			return s.Call1(tm, a, a)
		}
		if a.IsNumber() {
			return NilValue(), fmt.Errorf("number has no integer representation")
		}
		return NilValue(), fmt.Errorf("attempt to perform bitwise operation on a %s value", s.objTypeName(a))
	default:
		return NilValue(), fmt.Errorf("invalid arithmetic op %d", op)
	}
}

func (s *State) callBinArithTM(tm TM, a, b Value) (Value, error) {
	fn := s.getTMByObj(a, tm)
	if fn.IsNil() {
		fn = s.getTMByObj(b, tm)
	}
	if !fn.IsNil() {
		return s.Call1(fn, a, b)
	}
	bad := a
	if a.IsNumber() {
		bad = b
	}
	return NilValue(), fmt.Errorf("attempt to perform arithmetic on a %s value", s.objTypeName(bad))
}

func (s *State) callBinBitTM(tm TM, a, b Value, oka bool) (Value, error) {
	fn := s.getTMByObj(a, tm)
	if fn.IsNil() {
		fn = s.getTMByObj(b, tm)
	}
	if !fn.IsNil() {
		return s.Call1(fn, a, b)
	}
	bad := a
	if oka {
		bad = b
	}
	if bad.IsNumber() {
		return NilValue(), fmt.Errorf("number has no integer representation")
	}
	return NilValue(), fmt.Errorf("attempt to perform bitwise operation on a %s value", s.objTypeName(bad))
}

// Concat concatenates vals right-to-left honoring __concat metamethods (matching lua_concat).
// All operands and intermediate folded results remain explicitly rooted in tempRoots until
// folding completes so GC triggered inside __concat cannot collect earlier operands.
func (s *State) Concat(vals []Value) (Value, error) {
	n := len(vals)
	if n == 0 {
		ls, err := s.TryIntern("")
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}
	if n == 1 {
		return vals[0], nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	// Copy to avoid mutating caller slice while folding right-to-left, and root all operands.
	work := make([]Value, n)
	for i, v := range vals {
		work[i] = v
		s.PinTemp(v)
	}
	for n > 1 {
		top := work[n-1]
		prev := work[n-2]
		if (prev.IsString() || prev.IsNumber()) && (top.IsString() || top.IsNumber()) {
			// Batch contiguous string/number run from the right.
			start := n - 2
			for start > 0 && (work[start-1].IsString() || work[start-1].IsNumber()) {
				start--
			}
			var totalLen int64
			var numStrs []string
			for i := start; i < n; i++ {
				var segLen int64
				if work[i].IsString() {
					segLen = int64(s.asString(work[i]).Len)
				} else {
					ns := s.FormatValue(work[i])
					segLen = int64(len(ns))
					numStrs = append(numStrs, ns)
				}
				if totalLen > math.MaxInt64-segLen-int64(luaStringHeaderSize)-1 {
					return NilValue(), s.memError()
				}
				totalLen += segLen
				if totalLen > (1<<30) || (s.memLimit > 0 && totalLen+int64(luaStringHeaderSize)+1 > s.memLimit) {
					return NilValue(), s.memError()
				}
			}
			if totalLen > 0 && (totalLen > (1<<30) || (s.memLimit > 0 && totalLen+int64(luaStringHeaderSize)+1 > s.memLimit-s.MemoryUsage())) {
				if err := s.checkMem(totalLen + int64(luaStringHeaderSize) + 1); err != nil {
					return NilValue(), err
				}
			}
			cancelFn := s.nativeCancelFunc()
			var sb strings.Builder
			if cancelFn == nil {
				sb.Grow(int(totalLen))
			} else {
				if totalLen > strCloneCancelChunk {
					if err := cancelFn(); err != nil {
						return NilValue(), err
					}
				}
				sb.Grow(int(min(totalLen, strCloneCancelChunk)))
			}
			copyWork := 0
			ni := 0
			for i := start; i < n; i++ {
				var part string
				if work[i].IsString() {
					part = s.asString(work[i]).Str()
				} else {
					part = numStrs[ni]
					ni++
				}
				if cancelFn != nil && len(part) > 0 {
					for off := 0; off < len(part); {
						rem := len(part) - off
						step := min(rem, strCloneCancelChunk-copyWork)
						sb.WriteString(part[off : off+step])
						off += step
						copyWork += step
						if copyWork >= strCloneCancelChunk {
							if err := cancelFn(); err != nil {
								return NilValue(), err
							}
							copyWork = 0
						}
					}
				} else {
					sb.WriteString(part)
				}
			}
			ls, err := s.TryIntern(sb.String())
			if err != nil {
				return NilValue(), err
			}
			sv := StringValue(ls)
			s.PinTemp(sv)
			work[start] = sv
			n = start + 1
			continue
		}
		tm := s.getTMByObj(prev, TMConcat)
		if tm.IsNil() {
			tm = s.getTMByObj(top, TMConcat)
		}
		if tm.IsNil() {
			bad := prev
			if prev.IsString() || prev.IsNumber() {
				bad = top
			}
			return NilValue(), fmt.Errorf("attempt to concatenate a %s value", s.objTypeName(bad))
		}
		res, err := s.Call1(tm, prev, top)
		if err != nil {
			return NilValue(), err
		}
		s.PinTemp(res)
		work[n-2] = res
		n--
	}
	return work[0], nil
}

// StringToNumber parses str using Lua 5.5 numeral rules (matching lua_stringtonumber).
func (s *State) StringToNumber(str string) (Value, bool) {
	iv, fv, isInt, ok, err := s.strToNum(str)
	if err != nil || !ok {
		return NilValue(), false
	}
	if isInt {
		return IntValue(iv), true
	}
	return FloatValue(fv), true
}

// NumberToString formats a Lua numeric Value identically to Lua 5.5 lua_numbertocstring.
func NumberToString(v Value) (string, bool) {
	if v.IsInt() {
		return strconv.FormatInt(v.Int(), 10), true
	}
	if v.IsFloat() {
		return FormatFloat(v.Float()), true
	}
	return "", false
}

// LoadChunkWithMode compiles or undumps raw Lua text/binary bytes with explicit mode
// (e.g. "b", "t", "bt", or "" to disallow both text and binary chunks), matching lua_load.
func (s *State) LoadChunkWithMode(data []byte, chunkName, mode string) (Value, error) {
	if chunkName == "" {
		chunkName = "=?"
	}
	return s.loadChunkBytes(data, chunkName, mode, NilValue(), false)
}

// CopyThreadHook copies the host debug hook configuration from src to dst
// (matching PUC-Rio lstate.c:lua_newthread inheriting L->hook/hookmask/basehookcount).
func (s *State) CopyThreadHook(dst, src *Thread) {
	if dst == nil || src == nil || dst == src {
		return
	}
	s.clearHostHook(dst)
	dst.hook = NilValue()
	dst.hookMask = 0
	dst.baseHookCount = 0
	dst.hookCount = 0
	if src.hostHookRef != arena.NullGoHandle && src.hookMask != 0 && s.goRefs != nil {
		if slot, ok := s.goRefs.GetAs[hostHookSlot](src.hostHookRef); ok && slot.fn != nil {
			dst.hostHookRef = s.goRefs.Alloc(slot)
			dst.hookMask = src.hookMask
			dst.baseHookCount = src.baseHookCount
			dst.hookCount = src.baseHookCount
		}
	}
}

// SetHostHookWithTag installs or clears a Go-level debug hook on th with exact C-API mask
// semantics (matching lua_sethook: count is stored as baseHookCount without forcibly adding
// HookMaskCount to mask) and associates an opaque tag returned by ThreadHookState.
func (s *State) SetHostHookWithTag(th *Thread, fn HostHookFunc, tag uintptr, mask HookMask, count int) error {
	if th == nil {
		th = s.cur()
	}
	if th == nil {
		return fmt.Errorf("cannot set hook on nil thread")
	}
	if !s.ownsThread(th) {
		return fmt.Errorf("cannot set hook on thread belonging to another State")
	}
	const validMask = HookMaskCall | HookMaskRet | HookMaskLine | HookMaskCount
	mask &= validMask
	th.hook = NilValue()
	s.clearHostHook(th)
	if fn == nil || mask == 0 {
		th.hookMask = 0
		th.baseHookCount = count
		th.hookCount = count
		return nil
	}
	th.hostHookRef = s.goRefs.Alloc(hostHookSlot{fn: fn, tag: tag})
	th.hookMask = mask
	th.baseHookCount = count
	th.hookCount = count
	if !th.hookYielded {
		idx := th.nframe - 1
		frames := th.framesSlice(s.arena)
		for th == s.cur() && idx >= 0 && (frames[idx].kind == frameNative || frames[idx].kind == frameNativeCont) {
			idx--
		}
		if idx >= 0 {
			cf := &frames[idx]
			if cf.kind == frameLua && !cf.atCurrentPC && cf.pc > 0 {
				cf.dirty = true
				cf.oldPC = cf.pc - 1
			}
		}
	}
	return nil
}

// GetFuncParamName returns the 1-based parameter name of a Lua closure fn (matching
// PUC-Rio lua_getlocal(L, NULL, n)). Returns ("", false) for non-Lua functions or out-of-range n.
func (s *State) GetFuncParamName(fn Value, n int) (string, bool) {
	if !fn.IsClosure() {
		return "", false
	}
	p := s.boundProtoOf(s.asClosure(fn)).proto
	if n < 1 || n > int(p.NumParams) {
		return "", false
	}
	return findLocalName(p, n, 0)
}

// ThreadHookState reports th's active host hook tag (0 if none or a Lua hook),
// hook mask, and base hook count (matching lua_gethook / lua_gethookmask / lua_gethookcount).
func (s *State) ThreadHookState(th *Thread) (tag uintptr, mask HookMask, count int) {
	if th == nil {
		th = s.cur()
	}
	if th == nil {
		return 0, 0, 0
	}
	if th.hostHookRef != arena.NullGoHandle && s.goRefs != nil {
		if slot, ok := s.goRefs.GetAs[hostHookSlot](th.hostHookRef); ok {
			tag = slot.tag
		}
	}
	return tag, th.hookMask, th.baseHookCount
}

// GCControl executes a PUC-Rio Lua 5.5 lua_gc operation.
func (s *State) GCControl(what int, arg1 int64, arg2 int) int {
	if s.collector == nil {
		return -1
	}
	if s.collector.InFinalizer() && what != GCIsRunning && what != GCCount && what != GCCountB {
		return -1
	}
	switch what {
	case GCStop:
		s.collector.Stop()
		return 0
	case GCRestart:
		s.collector.Restart()
		return 0
	case GCCollect:
		s.CollectFull()
		return 0
	case GCCount:
		return int(s.MemoryUsage() >> 10)
	case GCCountB:
		return int(s.MemoryUsage() & 0x3FF)
	case GCStep:
		if s.collector.StepBytes(arg1) {
			return 1
		}
		return 0
	case GCIsRunning:
		if s.collector.IsRunning() {
			return 1
		}
		return 0
	case GCGen:
		prev := GCInc
		if s.collector.Mode() != arena.ModeIncremental {
			prev = GCGen
		}
		s.collector.SetMode(arena.ModeGenMinor)
		return prev
	case GCInc:
		prev := GCInc
		if s.collector.Mode() != arena.ModeIncremental {
			prev = GCGen
		}
		s.collector.SetMode(arena.ModeIncremental)
		return prev
	case GCParam:
		param := int(arg1)
		if param < 0 || param > arena.ParamStepSize {
			return -1
		}
		if arg2 >= 0 {
			return int(s.collector.SetParam(param, uint64(arg2), true))
		}
		return int(s.collector.SetParam(param, 0, false))
	default:
		return -1
	}
}

// DebugInfo mirrors PUC-Rio lua_Debug fields populated by lua_getinfo.
type DebugInfo struct {
	Name            string
	NameWhat        string
	What            string
	Source          string
	ShortSrc        string
	CurrentLine     int
	LineDefined     int
	LastLineDefined int
	Nups            uint8
	Nparams         uint8
	IsVararg        bool
	IsTailCall      bool
	ExtraArgs       uint8
	FTransfer       int
	NTransfer       int
	Func            Value
	ActiveLines     *Table
}

func (s *State) cStackFrameIndex(th *Thread, level int) int {
	if th == nil || level < 0 || level >= th.nframe {
		return -1
	}
	return th.nframe - 1 - level
}

// HasStackLevel reports whether th has an active call frame at 0-based level (lua_getstack).
func (s *State) HasStackLevel(th *Thread, level int) bool {
	if th == nil {
		th = s.cur()
	}
	return s.cStackFrameIndex(th, level) >= 0
}

// FrameIndexAtLevel returns the 0-based VM call-frame index corresponding to lua_getstack level,
// or -1 if level is out of range.
func (s *State) FrameIndexAtLevel(th *Thread, level int) int {
	if th == nil {
		th = s.cur()
	}
	return s.cStackFrameIndex(th, level)
}

func (s *State) validFrameIndex(th *Thread, frameIdx int) int {
	if th == nil || frameIdx < 0 || frameIdx >= th.nframe {
		return -1
	}
	return frameIdx
}

// GetDebugInfo populates DebugInfo for either a stack frame (useFunc == false, absolute 0-based frameIdx)
// or a specific function Value (useFunc == true), matching lua_getinfo.
func (s *State) GetDebugInfo(th *Thread, frameIdx int, fn Value, useFunc bool, needActiveLines bool) (DebugInfo, bool, error) {
	if th == nil {
		th = s.cur()
	}
	var info DebugInfo
	var cf *callFrame
	cfIdx := -1
	if !useFunc {
		cfIdx = s.validFrameIndex(th, frameIdx)
		if cfIdx < 0 {
			return info, false, nil
		}
		frames := th.framesSlice(s.arena)
		cf = &frames[cfIdx]
		if cf.kind == frameLua {
			if cl := s.frameClosure(cf); cl != nil {
				fn = ClosureValue(cl)
			}
		} else {
			fn = cf.nativeFn
			if fn.IsNil() {
				if cf.kind == framePCall {
					fn = s.GetGlobal("pcall")
				} else if cf.kind == frameXPCall {
					fn = s.GetGlobal("xpcall")
				}
			}
		}
	}
	info.Func = fn
	if cf != nil {
		info.FTransfer = int(cf.ftransfer)
		info.NTransfer = int(cf.ntransfer)
		info.IsTailCall = cf.isTailCall
		info.ExtraArgs = cf.extraArgs
		if cf.kind == frameLua {
			info.Name, info.NameWhat = s.funcNameFromCall(th, cfIdx)
		} else if !cf.topProtected {
			if cfIdx > 0 && th.framesSlice(s.arena)[cfIdx-1].kind == frameLua {
				info.Name, info.NameWhat = s.funcNameFromCall(th, cfIdx)
			}
			if info.Name == "" {
				if cf.kind == framePCall {
					info.Name = "pcall"
					info.NameWhat = "global"
				} else if cf.kind == frameXPCall {
					info.Name = "xpcall"
					info.NameWhat = "global"
				}
			}
		}
	}
	if fn.IsClosure() {
		p := s.boundProtoOf(s.asClosure(fn)).proto
		src := p.Source
		if p.NoSource {
			src = "=?"
		}
		info.Source = src
		info.ShortSrc = shortSrc(src)
		info.LineDefined = p.LineDefined
		info.LastLineDefined = p.LastLineDefined
		if p.LineDefined == 0 {
			info.What = "main"
		} else {
			info.What = "Lua"
		}
		info.CurrentLine = -1
		if cf != nil {
			pc := cf.pc
			if !cf.atCurrentPC && pc > 0 {
				pc--
			}
			info.CurrentLine = getFuncLine(p, pc)
		}
		info.Nups = uint8(len(p.Upvalues))
		info.Nparams = p.NumParams
		info.IsVararg = p.IsVararg()
		if needActiveLines {
			al, err := s.TryNewTable(0, 16)
			if err != nil {
				return info, false, err
			}
			mark := s.PinTempMark()
			s.PinTemp(TableValue(al))
			startPC := 0
			if len(p.Code) > 0 && p.Code[0].Op() == bytecode.OP_VARARGPREP {
				startPC = 1
			}
			for pc := startPC; pc < len(p.LineInfo); pc++ {
				if ln := getFuncLine(p, pc); ln > 0 {
					al.RawSetInt(s, int64(ln), TrueValue())
					if merr := s.ConsumeMemErr(); merr != nil {
						s.UnpinTemp(mark)
						return info, false, merr
					}
				}
			}
			s.UnpinTemp(mark)
			info.ActiveLines = al
		}
	} else {
		info.Source = "=[C]"
		info.ShortSrc = "[C]"
		info.LineDefined = -1
		info.LastLineDefined = -1
		info.What = "C"
		info.CurrentLine = -1
		info.Nups = uint8(s.nativeUpvalCount(fn))
		info.Nparams = 0
		info.IsVararg = true
	}
	return info, true, nil
}

// GetLocal implements lua_getlocal for an absolute 0-based VM frame index and local index n.
func (s *State) GetLocal(th *Thread, frameIdx, n int) (string, Value, bool) {
	if th == nil {
		th = s.cur()
	}
	cfIdx := s.validFrameIndex(th, frameIdx)
	if cfIdx < 0 {
		return "", NilValue(), false
	}
	cf := &th.framesSlice(s.arena)[cfIdx]
	stack := th.stackSlice(s.arena)
	if cf.kind != frameLua {
		maxSlot := int(cf.ntransfer)
		if end := int(cf.ftransfer) + int(cf.ntransfer) - 1; end > maxSlot {
			maxSlot = end
		}
		if n < 1 || n > maxSlot || cf.base+n-1 >= len(stack) {
			return "", NilValue(), false
		}
		return "(C temporary)", stack[cf.base+n-1], true
	}
	p := s.boundProtoOf(s.frameClosure(cf)).proto
	if n < 0 {
		if p.Flag&bytecode.PFVarargHidden == 0 {
			return "", NilValue(), false
		}
		vi := -n
		if vi >= 1 && vi <= cf.nextraargs {
			return "(vararg)", stack[cf.base-cf.nextraargs+vi-1], true
		}
		return "", NilValue(), false
	}
	limit := frameLocalLimit(s, th, cfIdx)
	if n < 1 || n > limit {
		return "", NilValue(), false
	}
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	if name, ok := findLocalName(p, n, pc); ok {
		return name, th.localSlotValue(s, cf.base+n-1), true
	}
	return "(temporary)", th.localSlotValue(s, cf.base+n-1), true
}

// SetLocal implements lua_setlocal for an absolute 0-based VM frame index and local index n.
func (s *State) SetLocal(th *Thread, frameIdx, n int, val Value) (string, bool) {
	if th == nil {
		th = s.cur()
	}
	cfIdx := s.validFrameIndex(th, frameIdx)
	if cfIdx < 0 {
		return "", false
	}
	cf := &th.framesSlice(s.arena)[cfIdx]
	stack := th.stackSlice(s.arena)
	if cf.kind != frameLua {
		maxSlot := int(cf.ntransfer)
		if end := int(cf.ftransfer) + int(cf.ntransfer) - 1; end > maxSlot {
			maxSlot = end
		}
		if n < 1 || n > maxSlot || cf.base+n-1 >= len(stack) {
			return "", false
		}
		stack[cf.base+n-1] = val
		return "(C temporary)", true
	}
	p := s.boundProtoOf(s.frameClosure(cf)).proto
	if n < 0 {
		if p.Flag&bytecode.PFVarargHidden == 0 {
			return "", false
		}
		vi := -n
		if vi >= 1 && vi <= cf.nextraargs {
			stack[cf.base-cf.nextraargs+vi-1] = val
			return "(vararg)", true
		}
		return "", false
	}
	limit := frameLocalLimit(s, th, cfIdx)
	if n < 1 || n > limit {
		return "", false
	}
	th.setLocalSlotValue(s, cf.base+n-1, val)
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	if name, ok := findLocalName(p, n, pc); ok {
		return name, true
	}
	return "(temporary)", true
}

// Compile-time ABI assertions verifying that the exact struct layouts relied on by
// contrib/cext's read-only Arena fast paths never drift silently.
const (
	_ = uint(unsafe.Sizeof(Value{}) - 16)
	_ = uint(16 - unsafe.Sizeof(Value{}))
	_ = uint(unsafe.Offsetof(Value{}.bits) - 0)
	_ = uint(unsafe.Offsetof(Value{}.tag) - 8)

	_ = uint(unsafe.Sizeof(LuaString{}) - 32)
	_ = uint(32 - unsafe.Sizeof(LuaString{}))
	_ = uint(unsafe.Offsetof(LuaString{}.hdr) - 0)
	_ = uint(unsafe.Offsetof(LuaString{}.ID) - 8)
	_ = uint(unsafe.Offsetof(LuaString{}.Hash) - 16)
	_ = uint(unsafe.Offsetof(LuaString{}.Len) - 20)

	_ = uint(unsafe.Sizeof(Table{}) - 80)
	_ = uint(80 - unsafe.Sizeof(Table{}))
	_ = uint(unsafe.Offsetof(Table{}.hdr) - 0)
	_ = uint(unsafe.Offsetof(Table{}.shapeRef) - 12)
	_ = uint(unsafe.Offsetof(Table{}.metaRef) - 16)
	_ = uint(unsafe.Offsetof(Table{}.hashRef) - 20)
	_ = uint(unsafe.Offsetof(Table{}.arrRef) - 24)
	_ = uint(unsafe.Offsetof(Table{}.slotsRef) - 28)
	_ = uint(unsafe.Offsetof(Table{}.arrLen) - 32)
	_ = uint(unsafe.Offsetof(Table{}.arrCap) - 36)
	_ = uint(unsafe.Offsetof(Table{}.slotsLen) - 44)
	_ = uint(unsafe.Offsetof(Table{}.slotsCap) - 45)
	_ = uint(unsafe.Offsetof(Table{}.arrKind) - 46)
	_ = uint(unsafe.Offsetof(Table{}.tmFlags) - 47)
	_ = uint(unsafe.Offsetof(Table{}.inlineSlots) - 48)

	_ = uint(unsafe.Sizeof(Shape{}) - 128)
	_ = uint(128 - unsafe.Sizeof(Shape{}))
	_ = uint(unsafe.Offsetof(Shape{}.hdr) - 0)
	_ = uint(unsafe.Offsetof(Shape{}.keyVal) - 16)
	_ = uint(unsafe.Offsetof(Shape{}.parentRef) - 36)
	_ = uint(unsafe.Offsetof(Shape{}.transRef) - 44)
	_ = uint(unsafe.Offsetof(Shape{}.indexRef) - 48)
	_ = uint(unsafe.Offsetof(Shape{}.slot) - 52)
	_ = uint(unsafe.Offsetof(Shape{}.length) - 54)
	_ = uint(unsafe.Offsetof(Shape{}.transLen) - 56)
	_ = uint(unsafe.Offsetof(Shape{}.indexMask) - 60)
	_ = uint(unsafe.Offsetof(Shape{}.transSmall) - 64)

	_ = uint(unsafe.Sizeof(shapeTrans{}) - 16)
	_ = uint(16 - unsafe.Sizeof(shapeTrans{}))
	_ = uint(unsafe.Offsetof(shapeTrans{}.keyID) - 0)
	_ = uint(unsafe.Offsetof(shapeTrans{}.childRef) - 8)

	_ = uint(unsafe.Sizeof(shapeIndexEntry{}) - 8)
	_ = uint(8 - unsafe.Sizeof(shapeIndexEntry{}))
	_ = uint(unsafe.Offsetof(shapeIndexEntry{}.keyRef) - 0)
	_ = uint(unsafe.Offsetof(shapeIndexEntry{}.keyTag) - 4)
	_ = uint(unsafe.Offsetof(shapeIndexEntry{}.slot) - 5)

	_ = uint(unsafe.Sizeof(tableHash{}) - 32)
	_ = uint(32 - unsafe.Sizeof(tableHash{}))
	_ = uint(unsafe.Offsetof(tableHash{}.nodesRef) - 0)
	_ = uint(unsafe.Offsetof(tableHash{}.mask) - 4)
	_ = uint(unsafe.Offsetof(tableHash{}.live) - 20)

	_ = uint(unsafe.Sizeof(hashNode{}) - 40)
	_ = uint(40 - unsafe.Sizeof(hashNode{}))
	_ = uint(unsafe.Offsetof(hashNode{}.key) - 0)
	_ = uint(unsafe.Offsetof(hashNode{}.val) - 16)
	_ = uint(unsafe.Offsetof(hashNode{}.state) - 32)
)

// CApiLayoutInfo exposes read-only VM Value tag constants and GC flags for contrib/cext.
type CApiLayoutInfo struct {
	TagInt          uint64
	TagFloat        uint64
	TagNil          uint64
	TagFalse        uint64
	TagTrue         uint64
	TagLightUD      uint64
	TagTokenLightUD uint64
	TagStaticNative uint64
	TagFrozenString uint64
	TagString       uint64
	TagClosure      uint64
	TagNative       uint64
	TagTable        uint64
	TagUserdata     uint64
	TagThread       uint64
	TagFirstGC      uint64
	TagLastGC       uint64
	OptimizeEnabled bool
	MarkBlack       uint8
	TblFlagIsProto  uint8
	GCKindShortStr  uint8
	NodeLive        uint8
}

// ValueLayout returns the compile-time tag and layout constants for this VM build.
func ValueLayout() CApiLayoutInfo {
	return CApiLayoutInfo{
		TagInt:          tagInt,
		TagFloat:        tagFloat,
		TagNil:          tagNil,
		TagFalse:        tagFalse,
		TagTrue:         tagTrue,
		TagLightUD:      tagLightUD,
		TagTokenLightUD: tagTokenLightUD,
		TagStaticNative: tagStaticNative,
		TagFrozenString: tagFrozenString,
		TagString:       tagString,
		TagClosure:      tagClosure,
		TagNative:       tagNative,
		TagTable:        tagTable,
		TagUserdata:     tagUserdata,
		TagThread:       tagThread,
		TagFirstGC:      tagFirstGC,
		TagLastGC:       tagLastGC,
		OptimizeEnabled: OptimizeEnabled,
		MarkBlack:       arena.MarkBlack,
		TblFlagIsProto:  tblFlagIsProto,
		GCKindShortStr:  gcKindShortStr,
		NodeLive:        nodeLive,
	}
}

// ArenaEpochs returns State.arena's (tableEpoch, freeEpoch) monotonic counters.
func (s *State) ArenaEpochs() (tableEpoch, freeEpoch uint64) {
	if s.arena == nil {
		return 0, 0
	}
	return s.arena.Epochs()
}

// SnapshotArenaPtrs copies State.arena's live slab page and large span base pointers.
//
// SAFETY: Arena slab pages and large spans are noscan []byte backing arrays allocated on
// the Go heap and kept strongly referenced by State.arena for the lifetime of live Lua
// objects. Exposing these base addresses to C relies on Go's non-moving garbage collector
// keeping heap-allocated []byte backing arrays at stable addresses while referenced.
func (s *State) SnapshotArenaPtrs(dstPages, dstLarge []uintptr) ([]uintptr, []uintptr, uint64, uint64) {
	if s.arena == nil {
		return dstPages[:0], dstLarge[:0], 0, 0
	}
	return s.arena.SnapshotRawPtrs(dstPages, dstLarge)
}

// SnapshotFrozenStringPtrs copies the immutable process-wide frozen string arena's page pointers.
//
// SAFETY: frozenArena's noscan []byte pages are immutable and live for the entire process.
// Exposing their base addresses to C relies on Go's non-moving heap guarantee.
func (s *State) SnapshotFrozenStringPtrs(dstPages, dstLarge []uintptr) ([]uintptr, []uintptr) {
	if s.intern.frozenArena == nil {
		return dstPages[:0], dstLarge[:0]
	}
	p, l, _, _ := s.intern.frozenArena.SnapshotRawPtrs(dstPages, dstLarge)
	return p, l
}

// GCOtherWhite returns the current dead-white bitmask for State's collector (0 if none).
func (s *State) GCOtherWhite() uint8 {
	if s.collector == nil {
		return 0
	}
	return s.collector.OtherWhite()
}

// StrFreeEpoch returns a monotonic counter incremented whenever a dynamic short LuaString
// is unlinked/freed by GC (allowing contrib/cext to invalidate short-string caches only
// on string sweeps, not on unrelated table frees).
func (s *State) StrFreeEpoch() uint64 {
	return s.intern.strFreeEpoch
}

// StringDataAddr returns the address of ls's inline NUL-terminated payload bytes inside the
// Arena (matching PUC-Rio TString stable C string lifetime for lua_tolstring / lua_pushlstring).
//
// SAFETY: C extensions (such as lua-protobuf's pb.Slice) may retain this const char* across
// multiple C API calls while anchoring the corresponding LuaString in a stack slot, table,
// or userdata uservalue. This relies on: (1) Go's non-moving GC keeping noscan Arena []byte
// backing slabs at fixed addresses while pinned by State.arena (or frozenArena), and (2) Lua
// GC keeping the Arena slot and its slab page live (not freed or TrimIdle-reclaimed) as long
// as the LuaString remains reachable in Lua.
func StringDataAddr(ls *LuaString) uintptr {
	if ls == nil {
		return 0
	}
	return uintptr(unsafe.Add(unsafe.Pointer(ls), luaStringHeaderSize))
}
