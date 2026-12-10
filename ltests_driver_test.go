package moelua_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"

	"github.com/yuchanns/moelua"
)

// Pure black-box Go implementation of PUC-Rio Lua 5.5.1 ltests.c's public-API test library `T`.
// Imports ONLY Go stdlib and github.com/yuchanns/moelua (zero vm/compiler/bytecode/internal
// imports, zero escape hatches), allowing unmodified official third_party/lua/testes/*.lua
// scripts to exercise the real public package moelua Go 1.27 host API directly.

const (
	ltestRegistryIndex = -1001000
	ltestUpvalueBase   = -1001000 // upvalue i is ltestUpvalueBase - i (matching LUA_REGISTRYINDEX - i)
	ltestRIDXGlobals   = 2        // LUA_RIDX_GLOBALS
	ltestRIDXMain      = 3        // LUA_RIDX_MAINTHREAD
	ltestMemErrMsg     = "not enough memory"
)

var ltestStatCodes = [...]string{
	moelua.ErrOK:     "OK",
	moelua.ErrYield:  "YIELD",
	moelua.ErrRun:    "ERRRUN",
	moelua.ErrSyntax: "ERRSYNTAX",
	moelua.ErrMem:    ltestMemErrMsg,
	moelua.ErrErr:    "ERRERR",
	moelua.ErrFile:   "ERRFILE",
}

func ltestStatName(kind moelua.ErrorKind) string {
	if int(kind) >= 0 && int(kind) < len(ltestStatCodes) && ltestStatCodes[kind] != "" {
		return ltestStatCodes[kind]
	}
	return "ERRRUN"
}

func ltestErrKind(err error) moelua.ErrorKind {
	if err == nil {
		return moelua.ErrOK
	}
	if errors.Is(err, moelua.ErrYielded) {
		return moelua.ErrYield
	}
	if le, ok := errors.AsType[*moelua.LuaError](err); ok && le.Kind != moelua.ErrOK {
		return le.Kind
	}
	return moelua.ErrRun
}

// cStack models the local C API value stack for runC / xmove / persistent remote-state calls.
// Every stored value is GC-anchored via moelua.Handle so Lua GC cannot reclaim values sitting
// on a suspended or remote simulated C stack.
type cStack struct {
	s    *moelua.State
	vals []moelua.Value
	pins []moelua.Handle
}

func newCStack(s *moelua.State, initial ...moelua.Value) *cStack {
	cs := &cStack{s: s}
	for _, v := range initial {
		cs.push(v)
	}
	return cs
}

func (cs *cStack) release() {
	for i := range cs.pins {
		cs.pins[i].Release()
	}
	cs.vals = nil
	cs.pins = nil
}

func (cs *cStack) top() int { return len(cs.vals) }

func (cs *cStack) push(v moelua.Value) {
	if v.IsNone() {
		v = moelua.Nil()
	}
	cs.vals = append(cs.vals, v)
	cs.pins = append(cs.pins, cs.s.Pin(v))
}

func (cs *cStack) pop(n int) {
	if n <= 0 {
		return
	}
	if n > len(cs.vals) {
		n = len(cs.vals)
	}
	start := len(cs.vals) - n
	for i := start; i < len(cs.pins); i++ {
		cs.pins[i].Release()
	}
	cs.vals = cs.vals[:start]
	cs.pins = cs.pins[:start]
}

func (cs *cStack) popOne() moelua.Value {
	if len(cs.vals) == 0 {
		return moelua.None()
	}
	last := len(cs.vals) - 1
	v := cs.vals[last]
	cs.pins[last].Release()
	cs.vals = cs.vals[:last]
	cs.pins = cs.pins[:last]
	return v
}

func (cs *cStack) setAt(idx1 int, v moelua.Value) {
	if idx1 < 1 || idx1 > len(cs.vals) {
		return
	}
	if v.IsNone() {
		v = moelua.Nil()
	}
	cs.pins[idx1-1].Release()
	cs.vals[idx1-1] = v
	cs.pins[idx1-1] = cs.s.Pin(v)
}

func (cs *cStack) absIndex(idx int) int {
	if idx > 0 || idx <= ltestRegistryIndex {
		return idx
	}
	return len(cs.vals) + idx + 1
}

func (cs *cStack) get(idx int) moelua.Value {
	if idx == ltestRegistryIndex {
		return cs.s.Registry().Value()
	}
	if idx < ltestUpvalueBase {
		upIdx := ltestUpvalueBase - idx
		return cs.s.ClosureUpvalue(upIdx)
	}
	a := cs.absIndex(idx)
	if a < 1 || a > len(cs.vals) {
		return moelua.None()
	}
	return cs.vals[a-1]
}

func (cs *cStack) setTop(n int) {
	if n >= 0 {
		for len(cs.vals) > n {
			cs.popOne()
		}
		for len(cs.vals) < n {
			cs.push(moelua.Nil())
		}
		return
	}
	// Negative n removes -n-1 elements (matching lua_settop).
	keep := len(cs.vals) + n + 1
	if keep < 0 {
		keep = 0
	}
	for len(cs.vals) > keep {
		cs.popOne()
	}
}

func (cs *cStack) rotate(idx, n int) {
	a := cs.absIndex(idx)
	if a < 1 || a > len(cs.vals) {
		return
	}
	sub := cs.vals[a-1:]
	subPins := cs.pins[a-1:]
	m := len(sub)
	if m <= 1 {
		return
	}
	k := n % m
	if k < 0 {
		k += m
	}
	if k == 0 {
		return
	}
	// Right-rotate by k: last k elements move to front.
	split := m - k
	tmpV := append([]moelua.Value(nil), sub[split:]...)
	copy(sub[k:], sub[:split])
	copy(sub[:k], tmpV)
	tmpP := append([]moelua.Handle(nil), subPins[split:]...)
	copy(subPins[k:], subPins[:split])
	copy(subPins[:k], tmpP)
}

func (cs *cStack) remove(idx int) {
	a := cs.absIndex(idx)
	if a < 1 || a > len(cs.vals) {
		return
	}
	cs.pins[a-1].Release()
	copy(cs.vals[a-1:], cs.vals[a:])
	copy(cs.pins[a-1:], cs.pins[a:])
	last := len(cs.vals) - 1
	cs.vals = cs.vals[:last]
	cs.pins = cs.pins[:last]
}

func (cs *cStack) insert(idx int) {
	cs.rotate(idx, 1)
}

func (cs *cStack) replace(idx int) {
	v := cs.popOne()
	if idx < ltestUpvalueBase {
		upIdx := ltestUpvalueBase - idx
		cs.s.SetClosureUpvalue(upIdx, v)
		return
	}
	a := cs.absIndex(idx)
	if a >= 1 && a <= len(cs.vals) {
		cs.setAt(a, v)
	}
}

func (cs *cStack) copySlot(fromIdx, toIdx int) {
	v := cs.get(fromIdx)
	if toIdx < ltestUpvalueBase {
		cs.s.SetClosureUpvalue(ltestUpvalueBase-toIdx, v)
		return
	}
	a := cs.absIndex(toIdx)
	if a >= 1 && a <= len(cs.vals) {
		cs.setAt(a, v)
	}
}

// ltestEnv holds per-test-run state shared between the root State and sub-states created
// via T.newstate() / T.checkpanic(), mirroring ltests.c's Memcontrol and hook/state tables
// with zero package-global mutable state.
type ltestEnv struct {
	root         *moelua.State
	out          *bytes.Buffer
	errOut       *bytes.Buffer
	memLimit     int64
	maxMem       int64
	allocCount   int64 // -1 = unlimited; >= 0 = remaining allowed growth allocations
	failNext     bool
	states       map[uintptr]*moelua.State
	nextStateID  uintptr
	stateStacks  map[*moelua.State]*cStack
	threadStacks map[*moelua.State]map[uintptr]*cStack
	hookScripts  map[*moelua.State]map[uintptr]string

	warnMode     int // 0=normal, 1=allow, 2=store
	warnOn       bool
	warnBuf      strings.Builder
	warnLastCont bool
	warnErr      error
}

func newLTestEnv(root *moelua.State, out, errOut *bytes.Buffer) *ltestEnv {
	env := &ltestEnv{
		root:         root,
		out:          out,
		errOut:       errOut,
		allocCount:   -1,
		states:       map[uintptr]*moelua.State{},
		nextStateID:  0x1000,
		stateStacks:  map[*moelua.State]*cStack{},
		threadStacks: map[*moelua.State]map[uintptr]*cStack{},
		hookScripts:  map[*moelua.State]map[uintptr]string{},
	}
	root.SetAllocHook(env.allocHook)
	return env
}

func (e *ltestEnv) closeAll() {
	for st, cs := range e.stateStacks {
		cs.release()
		delete(e.stateStacks, st)
	}
	for st, m := range e.threadStacks {
		for _, cs := range m {
			cs.release()
		}
		delete(e.threadStacks, st)
	}
	for id, sub := range e.states {
		sub.SetAllocHook(nil)
		_ = sub.Close()
		delete(e.states, id)
	}
	if e.root != nil {
		e.root.SetAllocHook(nil)
	}
}

func (e *ltestEnv) totalMem() int64 {
	var total int64
	if e.root != nil {
		total += e.root.MemoryUsage()
	}
	for _, sub := range e.states {
		total += sub.MemoryUsage()
	}
	if total > e.maxMem {
		e.maxMem = total
	}
	return total
}

func (e *ltestEnv) allocHook(oldBytes, newBytes int64) bool {
	if newBytes <= oldBytes {
		return true
	}
	if e.failNext {
		e.failNext = false
		return false
	}
	if e.allocCount >= 0 {
		if e.allocCount == 0 {
			return false
		}
		e.allocCount--
	}
	delta := newBytes - oldBytes
	after := e.totalMem() + delta
	if after > e.maxMem {
		e.maxMem = after
	}
	if e.memLimit > 0 && after > e.memLimit {
		return false
	}
	return true
}

func (e *ltestEnv) stateStack(st *moelua.State) *cStack {
	cs, ok := e.stateStacks[st]
	if !ok {
		cs = newCStack(st)
		e.stateStacks[st] = cs
	}
	return cs
}

func (e *ltestEnv) threadStack(st *moelua.State, th moelua.Thread) *cStack {
	ptr := st.ToPointer(th.Value())
	m := e.threadStacks[st]
	if m == nil {
		m = map[uintptr]*cStack{}
		e.threadStacks[st] = m
	}
	cs, ok := m[ptr]
	if !ok {
		cs = newCStack(st)
		m[ptr] = cs
	}
	return cs
}

func (e *ltestEnv) releaseStateStacks(st *moelua.State) {
	if cs, ok := e.stateStacks[st]; ok {
		cs.release()
		delete(e.stateStacks, st)
	}
	if m, ok := e.threadStacks[st]; ok {
		for _, cs := range m {
			cs.release()
		}
		delete(e.threadStacks, st)
	}
	delete(e.hookScripts, st)
}

func (e *ltestEnv) makeWarnFunc(st *moelua.State) moelua.WarnFunc {
	return func(msg string, toCont bool) {
		if !e.warnLastCont && !toCont && len(msg) > 0 && msg[0] == '@' {
			if e.warnBuf.Len() > 0 {
				e.warnErr = fmt.Errorf("control warning during warning: %s (%s)", msg, e.warnBuf.String())
				return
			}
			switch msg {
			case "@off":
				e.warnOn = false
			case "@on":
				e.warnOn = true
			case "@normal":
				e.warnMode = 0
			case "@allow":
				e.warnMode = 1
			case "@store":
				e.warnMode = 2
			default:
				e.warnErr = fmt.Errorf("invalid control warning in test mode: %s", msg)
			}
			return
		}
		e.warnLastCont = toCont
		e.warnBuf.WriteString(msg)
		if !toCont {
			full := e.warnBuf.String()
			e.warnBuf.Reset()
			prev, _ := st.GetGlobal("_WARN")
			if prev.ToBool() {
				e.warnErr = fmt.Errorf("unhandled warning in store mode: %s (next: %s)", st.FormatValue(prev), full)
				return
			}
			switch e.warnMode {
			case 0: // normal
				if e.warnOn && (len(full) == 0 || full[0] != '#') {
					e.warnErr = fmt.Errorf("unexpected warning in test mode: %s", full)
					return
				}
				if e.warnOn && e.errOut != nil {
					_, _ = fmt.Fprintf(e.errOut, "Lua warning: %s\n", full)
				}
			case 1: // allow
				if e.warnOn && e.errOut != nil {
					_, _ = fmt.Fprintf(e.errOut, "Lua warning: %s\n", full)
				}
			case 2: // store
				sv, err := st.String(full)
				if err == nil {
					_ = st.SetGlobal("_WARN", sv)
				}
			}
		}
	}
}

func cLibMaskToMoeLua(bits int64) moelua.LibMask {
	var m moelua.LibMask
	if bits&(1<<0) != 0 {
		m |= moelua.LibBase | moelua.LibBaseFile
	}
	if bits&(1<<1) != 0 {
		m |= moelua.LibPackage
	}
	if bits&(1<<2) != 0 {
		m |= moelua.LibCoroutine
	}
	if bits&(1<<3) != 0 {
		m |= moelua.LibDebug
	}
	if bits&(1<<4) != 0 {
		m |= moelua.LibIO
	}
	if bits&(1<<5) != 0 {
		m |= moelua.LibMath
	}
	if bits&(1<<6) != 0 {
		m |= moelua.LibOS
	}
	if bits&(1<<7) != 0 {
		m |= moelua.LibString
	}
	if bits&(1<<8) != 0 {
		m |= moelua.LibTable
	}
	if bits&(1<<9) != 0 {
		m |= moelua.LibUTF8
	}
	return m
}

func (e *ltestEnv) install(st *moelua.State, setGlobal bool) (moelua.Value, error) {
	st.SetWarnFunc(e.makeWarnFunc(st))
	if err := st.SetGlobal("_WARN", moelua.Bool(false)); err != nil {
		return moelua.Nil(), err
	}
	// Pre-intern stat codes in registry (matching ltests.c:regcodes) to avoid OOM when pushing them.
	reg := st.Registry()
	for _, sc := range ltestStatCodes {
		if sc != "" {
			if err := reg.SetString(sc, moelua.Bool(true)); err != nil {
				return moelua.Nil(), err
			}
		}
	}

	entries := []moelua.FuncEntry{
		{Name: "testC", Func: e.fnTestC},
		{Name: "makeCfunc", Func: e.fnMakeCfunc},
		{Name: "sethook", Func: e.fnSetHook},
		{Name: "resume", Func: e.fnResume},
		{Name: "newstate", Func: e.fnNewState},
		{Name: "closestate", Func: e.fnCloseState},
		{Name: "loadlib", Func: e.fnLoadLib},
		{Name: "doremote", Func: e.fnDoRemote},
		{Name: "checkpanic", Func: e.fnCheckPanic},
		{Name: "totalmem", Func: e.fnTotalMem},
		{Name: "alloccount", Func: e.fnAllocCount},
		{Name: "allocfailnext", Func: e.fnAllocFailNext},
		{Name: "newuserdata", Func: e.fnNewUserdata},
		{Name: "pushuserdata", Func: e.fnPushUserdata},
		{Name: "udataval", Func: e.fnUdataVal},
		{Name: "ref", Func: e.fnRef},
		{Name: "getref", Func: e.fnGetRef},
		{Name: "unref", Func: e.fnUnref},
		{Name: "upvalue", Func: e.fnUpvalue},
		{Name: "externstr", Func: e.fnExternStr},
		{Name: "externKstr", Func: e.fnExternKStr},
		{Name: "doonnewstack", Func: e.fnDoOnNewStack},
		{Name: "s2d", Func: e.fnS2D},
		{Name: "d2s", Func: e.fnD2S},
		{Name: "num2int", Func: e.fnNum2Int},
		{Name: "makeseed", Func: e.fnMakeSeed},
		{Name: "log2", Func: e.fnLog2},
		{Name: "checkmemory", Func: e.fnCheckMemory},
	}

	lib, err := st.NewLib(entries)
	if err != nil {
		return moelua.Nil(), err
	}
	if setGlobal {
		if err := st.SetGlobal("T", lib.Value()); err != nil {
			return moelua.Nil(), err
		}
	}
	return lib.Value(), nil
}

func (e *ltestEnv) getSubState(st *moelua.State, args []moelua.Value) (*moelua.State, uintptr, error) {
	if len(args) < 1 {
		return nil, 0, st.ArgError(1, "state expected")
	}
	addr, ok := args[0].LightUserdata()
	if !ok || addr == 0 {
		return nil, 0, st.ArgError(1, "state expected")
	}
	sub, exists := e.states[addr]
	if !exists || sub == nil {
		return nil, 0, st.ArgError(1, "state expected")
	}
	return sub, addr, nil
}

func (e *ltestEnv) fnCheckMemory(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
	return nil, nil
}

func (e *ltestEnv) fnTotalMem(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if len(args) == 0 || args[0].IsNone() {
		tot := e.totalMem()
		return []moelua.Value{moelua.Int(tot), moelua.Int(0), moelua.Int(e.maxMem)}, nil
	}
	if st.CanCoerceNumber(args[0]) {
		lim, err := st.CheckInt(args, 1)
		if err != nil {
			return nil, err
		}
		if lim <= 0 {
			e.memLimit = 0
		} else {
			e.memLimit = lim
		}
		return nil, nil
	}
	name, err := st.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	for tp := moelua.TypeNil; tp <= moelua.TypeThread; tp++ {
		if tp.String() == name {
			return []moelua.Value{moelua.Int(0)}, nil
		}
	}
	return nil, st.Errorf("unknown type '%s'", name)
}

func (e *ltestEnv) fnAllocCount(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if len(args) == 0 || args[0].IsNone() {
		e.allocCount = -1
		return nil, nil
	}
	n, err := st.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	e.allocCount = n
	return nil, nil
}

func (e *ltestEnv) fnAllocFailNext(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
	e.failNext = true
	return nil, nil
}

func (e *ltestEnv) fnRefTable(st *moelua.State, args []moelua.Value) moelua.Table {
	if len(args) >= 2 {
		if tbl, ok := st.TableOf(args[1]); ok {
			return tbl
		}
	}
	return st.Registry()
}

func (e *ltestEnv) fnRef(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	v, err := st.CheckAny(args, 1)
	if err != nil {
		return nil, err
	}
	tbl := e.fnRefTable(st, args)
	ref, err := tbl.Ref(v)
	if err != nil {
		return nil, err
	}
	return []moelua.Value{moelua.Int(int64(ref))}, nil
}

func (e *ltestEnv) fnGetRef(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	ref, err := st.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	tbl := e.fnRefTable(st, args)
	return []moelua.Value{tbl.GetInt(ref)}, nil
}

func (e *ltestEnv) fnUnref(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	ref, err := st.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	tbl := e.fnRefTable(st, args)
	tbl.Unref(int(ref))
	return nil, nil
}

func (e *ltestEnv) fnUpvalue(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	n, err := st.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	fn, err := st.CheckType(args, 1, moelua.TypeFunction)
	if err != nil {
		return nil, err
	}
	if len(args) < 3 || args[2].IsNone() {
		name, val, ok := st.GetUpvalue(fn, int(n))
		if !ok {
			return nil, nil
		}
		nv, err := st.String(name)
		if err != nil {
			return nil, err
		}
		return []moelua.Value{val, nv}, nil
	}
	name, ok := st.SetUpvalue(fn, int(n), args[2])
	if !ok {
		return []moelua.Value{moelua.Nil()}, nil
	}
	nv, err := st.String(name)
	if err != nil {
		return nil, err
	}
	return []moelua.Value{nv}, nil
}

func (e *ltestEnv) fnNewUserdata(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	sz, err := st.OptInt(args, 1, 0)
	if err != nil {
		return nil, err
	}
	nuv, err := st.OptInt(args, 2, 0)
	if err != nil {
		return nil, err
	}
	if sz < 0 || sz > math.MaxInt/2 {
		return nil, st.RaiseError("memory allocation error: block too big")
	}
	u, _, err := st.NewUserdataBytes(int(sz), int(nuv))
	if err != nil {
		return nil, err
	}
	return []moelua.Value{u}, nil
}

func (e *ltestEnv) fnPushUserdata(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	u, err := st.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	return []moelua.Value{moelua.LightUserdata(uintptr(u))}, nil
}

func (e *ltestEnv) fnUdataVal(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if len(args) == 0 {
		return []moelua.Value{moelua.Int(0)}, nil
	}
	v := args[0]
	if addr, ok := v.LightUserdata(); ok {
		return []moelua.Value{moelua.Int(int64(addr))}, nil
	}
	if v.IsUserdata() {
		return []moelua.Value{moelua.Int(int64(st.ToPointer(v)))}, nil
	}
	return []moelua.Value{moelua.Int(0)}, nil
}

func (e *ltestEnv) fnDoOnNewStack(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	code, err := st.CheckBytes(args, 1)
	if err != nil {
		return nil, err
	}
	th, err := st.NewThread()
	if err != nil {
		return nil, err
	}
	pinTh := st.Pin(th.Value())
	defer pinTh.Release()
	fn, lerr := st.LoadBytes(string(code), code, moelua.LoadModeText)
	if lerr != nil {
		return []moelua.Value{moelua.Int(int64(ltestErrKind(lerr)))}, nil
	}
	pinFn := st.Pin(fn)
	defer pinFn.Release()
	if err := th.Start(fn); err != nil {
		return []moelua.Value{moelua.Int(int64(ltestErrKind(err)))}, nil
	}
	_, _, rerr := th.Resume()
	return []moelua.Value{moelua.Int(int64(ltestErrKind(rerr)))}, nil
}

func (e *ltestEnv) fnS2D(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	b, err := st.CheckBytes(args, 1)
	if err != nil {
		return nil, err
	}
	if len(b) < 8 {
		return nil, st.ArgError(1, "string too short for double")
	}
	bits64 := binary.LittleEndian.Uint64(b[:8])
	return []moelua.Value{moelua.Float(math.Float64frombits(bits64))}, nil
}

func (e *ltestEnv) fnD2S(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	f, err := st.CheckNumber(args, 1)
	if err != nil {
		return nil, err
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], math.Float64bits(f))
	v, err := st.Bytes(buf[:])
	if err != nil {
		return nil, err
	}
	return []moelua.Value{v}, nil
}

func (e *ltestEnv) fnNum2Int(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if len(args) == 0 {
		return []moelua.Value{moelua.Int(0)}, nil
	}
	i, _ := st.ToInteger(args[0])
	return []moelua.Value{moelua.Int(i)}, nil
}

func (e *ltestEnv) fnMakeSeed(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
	return []moelua.Value{moelua.Int(int64(moelua.MakeSeed()))}, nil
}

func (e *ltestEnv) fnLog2(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	x, err := st.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	u := uint32(x)
	if u == 0 {
		return []moelua.Value{moelua.Int(0)}, nil
	}
	return []moelua.Value{moelua.Int(int64(bits.Len32(u - 1)))}, nil
}

func (e *ltestEnv) fnNewState(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
	// Respect allocCount / failNext / memLimit on state creation (matching ltests.c:newstate).
	const estStateInitBytes = 4096
	if e.failNext {
		e.failNext = false
		return []moelua.Value{moelua.Nil()}, nil
	}
	if e.allocCount >= 0 {
		if e.allocCount == 0 {
			return []moelua.Value{moelua.Nil()}, nil
		}
		e.allocCount--
	}
	if e.memLimit > 0 && e.totalMem()+estStateInitBytes > e.memLimit {
		return []moelua.Value{moelua.Nil()}, nil
	}
	sub := moelua.New(
		moelua.WithLibs(moelua.LibNone),
		moelua.WithNoEnv(),
		moelua.WithOutput(e.out),
		moelua.WithErrorOutput(e.errOut),
	)
	sub.SetAllocHook(e.allocHook)
	id := e.nextStateID
	e.nextStateID += 8
	e.states[id] = sub
	return []moelua.Value{moelua.LightUserdata(id)}, nil
}

func (e *ltestEnv) fnCloseState(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	sub, id, err := e.getSubState(st, args)
	if err != nil {
		return nil, err
	}
	e.releaseStateStacks(sub)
	delete(e.states, id)
	_ = sub.Close()
	return nil, nil
}

func (e *ltestEnv) fnLoadLib(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	sub, _, err := e.getSubState(st, args)
	if err != nil {
		return nil, err
	}
	loadBits, err := st.CheckInt(args, 2)
	if err != nil {
		return nil, err
	}
	preloadBits, err := st.CheckInt(args, 3)
	if err != nil {
		return nil, err
	}
	if err := sub.OpenSelectedLibs(cLibMaskToMoeLua(loadBits), cLibMaskToMoeLua(preloadBits)); err != nil {
		return nil, err
	}
	// Match ltests.c:1363-1369: requiref(L1, "T", luaB_opentests, 0), then verify second
	// requiref(L1, "T", ..., 1) returns the same module without re-invoking loader.
	v1, err := sub.RequireLib("T", func(s2 *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		v, err := e.install(s2, false)
		if err != nil {
			return nil, err
		}
		return []moelua.Value{v}, nil
	}, false)
	if err != nil {
		return nil, err
	}
	if v1.Type() != moelua.TypeTable {
		return nil, st.RaiseError("RequireLib T did not return table")
	}
	v2, err := sub.RequireLib("T", func(_ *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
		return nil, fmt.Errorf("RequireLib unexpectedly reloaded T")
	}, true)
	if err != nil {
		return nil, err
	}
	if !sub.RawEqual(v1, v2) {
		return nil, st.RaiseError("RequireLib T mismatch")
	}
	return nil, nil
}

func (e *ltestEnv) fnDoRemote(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	sub, _, err := e.getSubState(st, args)
	if err != nil {
		return nil, err
	}
	code, err := st.CheckBytes(args, 2)
	if err != nil {
		return nil, err
	}
	e.stateStack(sub).setTop(0)
	fn, lerr := sub.LoadBytes(string(code), code, moelua.LoadModeText)
	if lerr != nil {
		msgVal, _ := st.String(lerr.Error())
		return []moelua.Value{moelua.Nil(), msgVal, moelua.Int(int64(ltestErrKind(lerr)))}, nil
	}
	res, perr := sub.ProtectedCall(fn, moelua.Nil())
	if perr != nil {
		msg := perr.Error()
		if le, ok := errors.AsType[*moelua.LuaError](perr); ok {
			if _, str, okStr, _ := sub.CoerceString(le.Val); okStr {
				msg = str
			}
		}
		msgVal, _ := st.String(msg)
		return []moelua.Value{moelua.Nil(), msgVal, moelua.Int(int64(ltestErrKind(perr)))}, nil
	}
	out := make([]moelua.Value, len(res))
	for i, rv := range res {
		if _, str, okStr, _ := sub.CoerceString(rv); okStr {
			sv, serr := st.String(str)
			if serr != nil {
				return nil, serr
			}
			out[i] = sv
		} else {
			out[i] = moelua.Nil()
		}
	}
	return out, nil
}

func (e *ltestEnv) fnCheckPanic(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	code, err := st.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	panicCode, err := st.OptString(args, 2, "")
	if err != nil {
		return nil, err
	}
	// Check if state creation itself fails under current memory/alloc constraints (ltests.c:1438).
	if e.failNext {
		e.failNext = false
		return singleString(st, ltestMemErrMsg)
	}
	if e.allocCount >= 0 && e.allocCount == 0 {
		return singleString(st, ltestMemErrMsg)
	}
	sub := moelua.New(
		moelua.WithLibs(moelua.LibNone),
		moelua.WithNoEnv(),
		moelua.WithOutput(e.out),
		moelua.WithErrorOutput(e.errOut),
	)
	defer func() {
		e.releaseStateStacks(sub)
		sub.SetAllocHook(nil)
		_ = sub.Close()
	}()
	sub.SetAllocHook(e.allocHook)

	type panicEscape struct{ msg string }
	var resultMsg string
	panicked := false

	sub.AtPanic(func(ps *moelua.State, perr error) {
		var errVal moelua.Value
		if le, ok := errors.AsType[*moelua.LuaError](perr); ok {
			errVal = le.Val
		} else {
			errVal, _ = ps.String(perr.Error())
		}
		pstk := newCStack(ps, errVal)
		defer pstk.release()
		if panicCode != "" {
			_, _ = e.runC(ps, pstk, panicCode)
		}
		topVal := pstk.get(-1)
		msg := perr.Error()
		if _, s, ok, _ := ps.CoerceString(topVal); ok {
			msg = s
		} else if topVal.IsString() {
			msg, _ = ps.ToString(topVal)
		}
		panic(panicEscape{msg: msg})
	})

	func() {
		defer func() {
			if r := recover(); r != nil {
				if pe, ok := r.(panicEscape); ok {
					panicked = true
					resultMsg = pe.msg
					return
				}
				panic(r)
			}
		}()
		cs := newCStack(sub)
		defer cs.release()
		_, _ = e.runC(sub, cs, code)
	}()

	if !panicked {
		return singleString(st, "no errors")
	}
	return singleString(st, resultMsg)
}

func (e *ltestEnv) fnExternKStr(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	str, err := st.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	v, err := st.ExternalStringReadOnly(str, nil)
	if err != nil {
		return nil, err
	}
	return []moelua.Value{v}, nil
}

func (e *ltestEnv) fnExternStr(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	b, err := st.CheckBytes(args, 1)
	if err != nil {
		return nil, err
	}
	v, err := st.ExternalString(b, func() {})
	if err != nil {
		return nil, err
	}
	return []moelua.Value{v}, nil
}

func (e *ltestEnv) fnMakeCfunc(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if _, err := st.CheckString(args, 1); err != nil {
		return nil, err
	}
	fn, err := st.NewFunc("Cfunc", func(cst *moelua.State, callArgs []moelua.Value) ([]moelua.Value, error) {
		codeVal := cst.ClosureUpvalue(1)
		code, ok := cst.ToString(codeVal)
		if !ok {
			return nil, cst.RaiseError("attempt to runC null script")
		}
		cs := newCStack(cst, callArgs...)
		defer cs.release()
		return e.runC(cst, cs, code)
	}, args...)
	if err != nil {
		return nil, err
	}
	return []moelua.Value{fn}, nil
}

func (e *ltestEnv) fnTestC(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if len(args) >= 1 && args[0].IsLightUserdata() {
		sub, _, err := e.getSubState(st, args)
		if err != nil {
			return nil, err
		}
		code, err := st.CheckString(args, 2)
		if err != nil {
			return nil, err
		}
		cs := e.stateStack(sub)
		res, rerr := e.runC(sub, cs, code)
		if rerr != nil {
			return nil, rerr
		}
		// Match ltests.c:1890-1903: marshal L1 return values back to L (bool -> bool, else string).
		out := make([]moelua.Value, len(res))
		for i, v := range res {
			if v.IsBool() {
				out[i] = moelua.Bool(v.ToBool())
			} else if _, s, ok, _ := sub.CoerceString(v); ok {
				sv, serr := st.String(s)
				if serr != nil {
					return nil, serr
				}
				out[i] = sv
			} else {
				out[i] = moelua.Nil()
			}
		}
		return out, nil
	}
	if len(args) >= 1 && args[0].IsThread() {
		th, ok := st.ThreadOf(args[0])
		if !ok {
			return nil, st.ArgError(1, "thread expected")
		}
		code, err := st.CheckString(args, 2)
		if err != nil {
			return nil, err
		}
		// Run the C script inside th via th.Call so errors propagate as unprotected on th.
		runner, err := st.NewFunc("testC_thread", func(cst *moelua.State, _ []moelua.Value) ([]moelua.Value, error) {
			cs := e.threadStack(cst, th)
			return e.runC(cst, cs, code)
		})
		if err != nil {
			return nil, err
		}
		pinR := st.Pin(runner)
		defer pinR.Release()
		return th.Call(runner)
	}
	code, err := st.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	cs := newCStack(st, args...)
	defer cs.release()
	return e.runC(st, cs, code)
}

func (e *ltestEnv) setHookAux(st *moelua.State, mask moelua.HookMask, count int, script string) {
	if script == "" {
		st.ClearHostHook()
		return
	}
	cur, _ := st.CurrentThread()
	ptr := st.ToPointer(cur.Value())
	m := e.hookScripts[st]
	if m == nil {
		m = map[uintptr]string{}
		e.hookScripts[st] = m
	}
	m[ptr] = script
	st.SetHostHook(func(hst *moelua.State, ev moelua.HookEvent, line int) error {
		curTh, _ := hst.CurrentThread()
		scpt := e.hookScripts[hst][hst.ToPointer(curTh.Value())]
		if scpt == "" {
			return nil
		}
		evName := "call"
		switch ev {
		case moelua.HookCall:
			evName = "call"
		case moelua.HookReturn:
			evName = "ret"
		case moelua.HookLine:
			evName = "line"
		case moelua.HookCount:
			evName = "count"
		case moelua.HookTailCall:
			evName = "tailcall"
		}
		evVal, err := hst.String(evName)
		if err != nil {
			return err
		}
		cs := newCStack(hst, evVal, moelua.Int(int64(line)))
		defer cs.release()
		_, rerr := e.runC(hst, cs, scpt)
		if errors.Is(rerr, moelua.ErrYielded) {
			return moelua.ErrHookYield
		}
		return rerr
	}, mask, count)
}

func (e *ltestEnv) fnSetHook(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if len(args) == 0 || args[0].IsNoneOrNil() {
		st.ClearHostHook()
		return nil, nil
	}
	script, err := st.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	smask, err := st.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	count, err := st.OptInt(args, 3, 0)
	if err != nil {
		return nil, err
	}
	var mask moelua.HookMask
	if strings.ContainsRune(smask, 'c') {
		mask |= moelua.HookMaskCall
	}
	if strings.ContainsRune(smask, 'r') {
		mask |= moelua.HookMaskRet
	}
	if strings.ContainsRune(smask, 'l') {
		mask |= moelua.HookMaskLine
	}
	if count > 0 {
		mask |= moelua.HookMaskCount
	}
	e.setHookAux(st, mask, int(count), script)
	return nil, nil
}

func (e *ltestEnv) fnResume(st *moelua.State, args []moelua.Value) ([]moelua.Value, error) {
	if len(args) == 0 {
		return nil, st.ArgError(1, "coroutine expected")
	}
	co, ok := st.ThreadOf(args[0])
	if !ok {
		return nil, st.ArgError(1, "coroutine expected")
	}
	_, _, err := co.Resume()
	if err != nil {
		var errVal moelua.Value
		if le, ok := errors.AsType[*moelua.LuaError](err); ok {
			errVal = le.Val
		} else {
			errVal, _ = st.String(err.Error())
		}
		return []moelua.Value{moelua.Bool(false), errVal}, nil
	}
	return []moelua.Value{moelua.Bool(true)}, nil
}

// --- runC mini-DSL parser & executor (1:1 with third_party/lua/ltests.c:runC) ---

type runCParser struct {
	src string
	pos int
}

func isRunCDelim(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == ',' || c == ';'
}

func (p *runCParser) skip() {
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if isRunCDelim(c) {
			p.pos++
		} else if c == '#' {
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.pos++
			}
		} else {
			break
		}
	}
}

func (p *runCParser) getString(st *moelua.State) (string, error) {
	p.skip()
	if p.pos >= len(p.src) {
		return "", nil
	}
	c := p.src[p.pos]
	if c == '"' || c == '\'' {
		quote := c
		p.pos++
		start := p.pos
		for p.pos < len(p.src) && p.src[p.pos] != quote {
			p.pos++
		}
		if p.pos >= len(p.src) {
			return "", st.Errorf("unfinished string in C script")
		}
		s := p.src[start:p.pos]
		p.pos++
		return s, nil
	}
	start := p.pos
	for p.pos < len(p.src) && !isRunCDelim(p.src[p.pos]) {
		p.pos++
	}
	return p.src[start:p.pos], nil
}

func (p *runCParser) getNum(st *moelua.State, cs *cStack) (int, error) {
	p.skip()
	if p.pos >= len(p.src) {
		return 0, st.Errorf("number expected ()")
	}
	switch p.src[p.pos] {
	case '.':
		p.pos++
		v := cs.popOne()
		n, _ := st.ToInteger(v)
		return int(n), nil
	case '*':
		p.pos++
		return cs.top(), nil
	case '!':
		p.pos++
		if p.pos >= len(p.src) {
			return 0, st.Errorf("bad ! constant")
		}
		ch := p.src[p.pos]
		p.pos++
		switch ch {
		case 'G':
			return ltestRIDXGlobals, nil
		case 'M':
			return ltestRIDXMain, nil
		default:
			return 0, st.Errorf("bad !%c constant", ch)
		}
	}
	sig := 1
	if p.src[p.pos] == '-' {
		sig = -1
		p.pos++
	}
	if p.pos >= len(p.src) || p.src[p.pos] < '0' || p.src[p.pos] > '9' {
		return 0, st.Errorf("number expected (%s)", p.src[p.pos:])
	}
	res := 0
	for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
		res = res*10 + int(p.src[p.pos]-'0')
		p.pos++
	}
	return sig * res, nil
}

func (p *runCParser) getIndex(st *moelua.State, cs *cStack) (int, error) {
	p.skip()
	if p.pos >= len(p.src) {
		return 0, st.Errorf("index expected")
	}
	switch p.src[p.pos] {
	case 'R':
		p.pos++
		return ltestRegistryIndex, nil
	case 'U':
		p.pos++
		n, err := p.getNum(st, cs)
		if err != nil {
			return 0, err
		}
		return ltestUpvalueBase - n, nil
	default:
		n, err := p.getNum(st, cs)
		if err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, nil
		}
		return cs.absIndex(n), nil
	}
}

var runCArithOps = map[byte]moelua.ArithOp{
	'+':  moelua.OpAdd,
	'-':  moelua.OpSub,
	'*':  moelua.OpMul,
	'%':  moelua.OpMod,
	'^':  moelua.OpPow,
	'/':  moelua.OpDiv,
	'\\': moelua.OpIDiv,
	'&':  moelua.OpBAnd,
	'|':  moelua.OpBOr,
	'~':  moelua.OpBXor,
	'<':  moelua.OpShl,
	'>':  moelua.OpShr,
	'_':  moelua.OpUnm,
	'!':  moelua.OpBNot,
}

func (e *ltestEnv) makeContFunc(savedVals []moelua.Value, kIdx int, contScript string, expectedRes int, pushErrOnFail bool) moelua.ContFunc {
	return func(cst *moelua.State, status moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
		sv, err := cst.String(ltestStatName(status))
		if err != nil {
			return nil, err
		}
		if err := cst.SetGlobal("status", sv); err != nil {
			return nil, err
		}
		if err := cst.SetGlobal("ctx", moelua.Int(int64(kIdx))); err != nil {
			return nil, err
		}
		cs := newCStack(cst, savedVals...)
		defer cs.release()
		if pushErrOnFail && status != moelua.ErrOK && status != moelua.ErrYield {
			if len(rargs) > 0 {
				cs.push(rargs[0])
			} else {
				cs.push(moelua.Nil())
			}
		} else if expectedRes < 0 {
			for _, rv := range rargs {
				cs.push(rv)
			}
		} else {
			for i := range expectedRes {
				if i < len(rargs) {
					cs.push(rargs[i])
				} else {
					cs.push(moelua.Nil())
				}
			}
		}
		return e.runC(cst, cs, contScript)
	}
}

func (e *ltestEnv) runC(st *moelua.State, cs *cStack, script string) ([]moelua.Value, error) {
	p := &runCParser{src: script}
	status := moelua.ErrOK

	for {
		inst, err := p.getString(st)
		if err != nil {
			return nil, err
		}
		if inst == "" {
			return nil, nil
		}

		switch inst {
		case "absindex":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Int(int64(idx)))

		case "append":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			tVal := cs.get(idx)
			tbl, ok := st.TableOf(tVal)
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			i := st.RawLen(tVal)
			v := cs.popOne()
			if err := tbl.SetInt(int64(i+1), v); err != nil {
				return nil, err
			}

		case "arith":
			p.skip()
			if p.pos >= len(p.src) {
				return nil, st.Errorf("arith op expected")
			}
			opCh := p.src[p.pos]
			p.pos++
			op, ok := runCArithOps[opCh]
			if !ok {
				return nil, st.Errorf("unknown arith op %q", opCh)
			}
			var a, b moelua.Value
			if op == moelua.OpUnm || op == moelua.OpBNot {
				a = cs.popOne()
				b = a
			} else {
				b = cs.popOne()
				a = cs.popOne()
			}
			res, err := st.Arith(op, a, b)
			if err != nil {
				return nil, err
			}
			cs.push(res)

		case "call":
			narg, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			nres, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			callArgs := make([]moelua.Value, narg)
			for i := narg - 1; i >= 0; i-- {
				callArgs[i] = cs.popOne()
			}
			fn := cs.popOne()
			res, err := st.Call(fn, callArgs...)
			if err != nil {
				return nil, err
			}
			pushResults(cs, res, nres)

		case "callk":
			narg, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			nres, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			kIdx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			contScript, _ := st.ToString(cs.get(kIdx))
			callArgs := make([]moelua.Value, narg)
			for i := narg - 1; i >= 0; i-- {
				callArgs[i] = cs.popOne()
			}
			fn := cs.popOne()
			saved := append([]moelua.Value(nil), cs.vals...)
			pins := pinAll(st, saved)
			cont := func(cst *moelua.State, stKind moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
				defer releaseAll(pins)
				return e.makeContFunc(saved, kIdx, contScript, nres, false)(cst, stKind, rargs)
			}
			res, err := st.CallCont(fn, callArgs, cont)
			if err != nil {
				if errors.Is(err, moelua.ErrYielded) {
					return nil, err
				}
				releaseAll(pins)
				return nil, err
			}
			releaseAll(pins)
			pushResults(cs, res, nres)

		case "pcall":
			narg, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			nres, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			msghIdx, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			msgh := moelua.Nil()
			if msghIdx != 0 {
				msgh = cs.get(msghIdx)
			}
			callArgs := make([]moelua.Value, narg)
			for i := narg - 1; i >= 0; i-- {
				callArgs[i] = cs.popOne()
			}
			fn := cs.popOne()
			res, perr := st.ProtectedCall(fn, msgh, callArgs...)
			if perr != nil {
				if errors.Is(perr, moelua.ErrYielded) {
					return nil, perr
				}
				status = ltestErrKind(perr)
				cs.push(errValue(st, perr))
			} else {
				status = moelua.ErrOK
				pushResults(cs, res, nres)
			}

		case "pcallk":
			narg, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			nres, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			kIdx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			contScript, _ := st.ToString(cs.get(kIdx))
			callArgs := make([]moelua.Value, narg)
			for i := narg - 1; i >= 0; i-- {
				callArgs[i] = cs.popOne()
			}
			fn := cs.popOne()
			saved := append([]moelua.Value(nil), cs.vals...)
			pins := pinAll(st, saved)
			cont := func(cst *moelua.State, stKind moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
				defer releaseAll(pins)
				return e.makeContFunc(saved, kIdx, contScript, nres, true)(cst, stKind, rargs)
			}
			res, perr := st.PCallCont(fn, moelua.Nil(), callArgs, cont)
			if perr != nil {
				if errors.Is(perr, moelua.ErrYielded) {
					return nil, perr
				}
				// Match PUC-Rio lapi.c:lua_pcallk: when yieldable with continuation k != nil,
				// a caught Lua error jumps to k(L, status, ctx) rather than returning.
				if le, ok := errors.AsType[*moelua.LuaError](perr); ok && st.IsYieldable() && contScript != "" {
					return cont(st, le.Kind, []moelua.Value{le.Val})
				}
				releaseAll(pins)
				status = ltestErrKind(perr)
				cs.push(errValue(st, perr))
			} else {
				releaseAll(pins)
				status = moelua.ErrOK
				pushResults(cs, res, nres)
			}

		case "checkstack":
			sz, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			msg, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			if err := st.CheckStackMsg(sz, msg); err != nil {
				return nil, err
			}

		case "rawcheckstack":
			sz, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(st.CheckStack(sz)))

		case "compare":
			opt, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			aIdx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			bIdx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			op := moelua.OpLe
			if len(opt) > 0 && opt[0] == 'E' {
				op = moelua.OpEq
			} else if len(opt) > 1 && opt[1] == 'T' {
				op = moelua.OpLt
			}
			ok, err := st.Compare(op, cs.get(aIdx), cs.get(bIdx))
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(ok))

		case "concat":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			vals := make([]moelua.Value, n)
			for i := n - 1; i >= 0; i-- {
				vals[i] = cs.popOne()
			}
			v, err := st.Concat(vals...)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "copy":
			from, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			to, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.copySlot(from, to)

		case "func2num":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			v := cs.get(idx)
			if _, ok := st.ToGoFunc(v); ok {
				cs.push(moelua.Int(int64(st.ToPointer(v))))
			} else {
				cs.push(moelua.Int(0))
			}

		case "getfield":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			key, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			v, err := st.Field(cs.get(idx), key)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "getglobal":
			name, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			v, err := st.GetGlobal(name)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "getmetatable":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			if mt, ok := st.GetMetatable(cs.get(idx)); ok {
				cs.push(mt.Value())
			} else {
				cs.push(moelua.Nil())
			}

		case "gettable":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			target := cs.get(idx)
			key := cs.popOne()
			v, err := st.Index(target, key)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "gettop":
			cs.push(moelua.Int(int64(cs.top())))

		case "gsub":
			a, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			b, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			c, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			_, s1, _, err := st.CoerceString(cs.get(a))
			if err != nil {
				return nil, err
			}
			_, s2, _, err := st.CoerceString(cs.get(b))
			if err != nil {
				return nil, err
			}
			_, s3, _, err := st.CoerceString(cs.get(c))
			if err != nil {
				return nil, err
			}
			v, err := st.GSub(s1, s2, s3)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "insert":
			idx, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.insert(idx)

		case "iscfunction":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).IsGoFunction()))

		case "isfunction":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).IsFunction()))

		case "isnil":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).IsNil()))

		case "isnull":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).IsNone()))

		case "isnumber":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(st.CanCoerceNumber(cs.get(idx))))

		case "isstring":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).CanCoerceString()))

		case "istable":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).IsTable()))

		case "isudataval":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).IsLightUserdata()))

		case "isuserdata":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).IsAnyUserdata()))

		case "len":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			v, err := st.Len(cs.get(idx))
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "Llen":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, err := st.LenInt(cs.get(idx))
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Int(n))

		case "loadfile":
			idx, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			fname, err := st.CheckString(cs.vals, cs.absIndex(idx))
			if err != nil {
				return nil, err
			}
			fn, lerr := st.LoadFile(fname, moelua.LoadModeText)
			if lerr != nil {
				cs.push(errValue(st, lerr))
			} else {
				cs.push(fn)
			}

		case "loadstring":
			idx, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			name, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			mode, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			src, err := st.CheckBytes(cs.vals, cs.absIndex(idx))
			if err != nil {
				return nil, err
			}
			fn, lerr := st.LoadBytes(name, src, moelua.LoadMode(mode))
			if lerr != nil {
				cs.push(errValue(st, lerr))
			} else {
				cs.push(fn)
			}

		case "newmetatable":
			name, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			mt, created, err := st.NewMetatable(name)
			if err != nil {
				return nil, err
			}
			cs.push(mt.Value())
			cs.push(moelua.Bool(created))

		case "newtable":
			tbl, err := st.NewTable(0, 0)
			if err != nil {
				return nil, err
			}
			cs.push(tbl.Value())

		case "newthread":
			th, err := st.NewThread()
			if err != nil {
				return nil, err
			}
			cs.push(th.Value())

		case "resetthread":
			cur, _ := st.CurrentThread()
			err := cur.Close()
			cs.push(moelua.Int(int64(ltestErrKind(err))))

		case "newuserdata":
			sz, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			u, _, err := st.NewUserdataBytes(sz)
			if err != nil {
				return nil, err
			}
			cs.push(u)

		case "next":
			tblVal := cs.get(-2)
			key := cs.popOne()
			tbl, ok := st.TableOf(tblVal)
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			nk, nv, hasNext, err := tbl.Next(key)
			if err != nil {
				return nil, err
			}
			if hasNext {
				cs.push(nk)
				cs.push(nv)
			}

		case "objsize":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Int(int64(st.RawLen(cs.get(idx)))))

		case "pop":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			prevTop := cs.top()
			cs.pop(n)
			if cs.top() < prevTop {
				if err := st.CloseSlot(cs.top() + 1); err != nil {
					return nil, err
				}
			}

		case "printstack":
			_, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}

		case "print":
			msg, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			if e.out != nil {
				_, _ = fmt.Fprintln(e.out, msg)
			}

		case "warningC":
			msg, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			st.Warning(msg, true)

		case "warning":
			msg, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			st.Warning(msg, false)

		case "pushbool":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(n != 0))

		case "pushcclosure":
			nuv, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			upvals := make([]moelua.Value, nuv)
			for i := nuv - 1; i >= 0; i-- {
				upvals[i] = cs.popOne()
			}
			fn, err := st.NewFunc("testC", e.fnTestC, upvals...)
			if err != nil {
				return nil, err
			}
			cs.push(fn)

		case "pushint":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Int(int64(n)))

		case "pushnil":
			cs.push(moelua.Nil())

		case "pushnum":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Float(float64(n)))

		case "pushstatus":
			sv, err := st.String(ltestStatName(status))
			if err != nil {
				return nil, err
			}
			cs.push(sv)

		case "pushstring":
			s, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			v, err := st.String(s)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "pushupvalueindex":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Int(int64(ltestUpvalueBase - n)))

		case "pushvalue":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(cs.get(idx))

		case "pushfstringI":
			fmtStr, _ := st.ToString(cs.get(-2))
			arg, _ := st.ToInteger(cs.get(-1))
			v, err := st.PushFString(fmtStr, int(arg))
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "pushfstringS":
			fmtStr, _ := st.ToString(cs.get(-2))
			arg, _ := st.ToString(cs.get(-1))
			v, err := st.PushFString(fmtStr, arg)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "pushfstringP":
			fmtStr, _ := st.ToString(cs.get(-2))
			arg := st.ToPointer(cs.get(-1))
			v, err := st.PushFString(fmtStr, arg)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "rawget":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			tbl, ok := st.TableOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			key := cs.popOne()
			cs.push(tbl.Get(key))

		case "rawgeti":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			tbl, ok := st.TableOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			cs.push(tbl.GetInt(int64(n)))

		case "rawgetp":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			tbl, ok := st.TableOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			cs.push(tbl.GetPtr(uintptr(n)))

		case "rawset":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			tbl, ok := st.TableOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			val := cs.popOne()
			key := cs.popOne()
			if err := tbl.Set(key, val); err != nil {
				return nil, err
			}

		case "rawseti":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			tbl, ok := st.TableOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			val := cs.popOne()
			if err := tbl.SetInt(int64(n), val); err != nil {
				return nil, err
			}

		case "rawsetp":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			tbl, ok := st.TableOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("table expected")
			}
			val := cs.popOne()
			if err := tbl.SetPtr(uintptr(n), val); err != nil {
				return nil, err
			}

		case "remove":
			idx, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.remove(idx)

		case "replace":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.replace(idx)

		case "resume":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			narg, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			co, ok := st.ThreadOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("thread expected")
			}
			curTh, _ := st.CurrentThread()
			coStk := cs
			sameStack := st.RawEqual(co.Value(), curTh.Value())
			if !sameStack {
				coStk = e.threadStack(st, co)
			}
			// Determine whether we are starting co fresh (or reusing a normally-finished LUA_OK
			// coroutine in C lua_resume style) vs resuming a suspended coroutine.
			var savedPrefix []moelua.Value
			var rargs []moelua.Value
			var rerr error
			var rres []moelua.Value
			var rstatus moelua.ThreadStatus

			coStatus := co.Status()
			if coStatus == moelua.ThreadDead && co.ErrKind() == moelua.ErrOK && coStk.top() >= narg+1 {
				// C lua_resume allows reusing a thread that finished normally (status == LUA_OK).
				if err := co.Close(); err == nil {
					coStatus = co.Status()
				}
			}
			if coStatus == moelua.ThreadOK && co.StackDepth() == 0 && coStk.top() >= narg+1 {
				rargs = make([]moelua.Value, narg)
				for i := narg - 1; i >= 0; i-- {
					rargs[i] = coStk.popOne()
				}
				fn := coStk.popOne()
				if sameStack {
					// Resuming main thread shadows existing stack values until co finishes
					// (matching coroutine.lua:802: "'resume' shadows previous stack!").
					savedPrefix = append([]moelua.Value(nil), coStk.vals...)
					coStk.setTop(0)
				}
				if serr := co.Start(fn); serr != nil {
					rerr = serr
				} else {
					rres, rstatus, rerr = co.Resume(rargs...)
				}
			} else {
				rargs = make([]moelua.Value, narg)
				for i := narg - 1; i >= 0; i-- {
					rargs[i] = coStk.popOne()
				}
				rres, rstatus, rerr = co.Resume(rargs...)
			}
			if sameStack && rerr == nil && rstatus != moelua.ThreadSuspended && savedPrefix != nil {
				// Restore shadowed stack prefix when main-thread coroutine finishes.
				for _, v := range savedPrefix {
					coStk.push(v)
				}
			}
			if sameStack && savedPrefix != nil && rstatus == moelua.ThreadSuspended {
				// Stash shadowed prefix in a dedicated shadow key on threadStacks (ptr ^ 1).
				shadow := newCStack(st, savedPrefix...)
				m := e.threadStacks[st]
				if m == nil {
					m = map[uintptr]*cStack{}
					e.threadStacks[st] = m
				}
				shadowKey := st.ToPointer(co.Value()) ^ 1
				if old, ok := m[shadowKey]; ok {
					old.release()
				}
				m[shadowKey] = shadow
			} else if sameStack && savedPrefix == nil && rerr == nil && rstatus != moelua.ThreadSuspended {
				shadowKey := st.ToPointer(co.Value()) ^ 1
				if m := e.threadStacks[st]; m != nil {
					if shadow, ok := m[shadowKey]; ok {
						coStk.setTop(0)
						for _, v := range shadow.vals {
							coStk.push(v)
						}
						shadow.release()
						delete(m, shadowKey)
					}
				}
			}
			if rerr != nil {
				status = ltestErrKind(rerr)
				coStk.push(errValue(st, rerr))
			} else if rstatus == moelua.ThreadSuspended {
				status = moelua.ErrYield
				if sameStack {
					coStk.setTop(0)
				}
				for _, rv := range rres {
					coStk.push(rv)
				}
			} else {
				status = moelua.ErrOK
				for _, rv := range rres {
					coStk.push(rv)
				}
			}

		case "traceback":
			msg, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			level, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			tb := st.Traceback(moelua.Thread{}, msg, level)
			v, err := st.String(tb)
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "threadstatus":
			cur, _ := st.CurrentThread()
			sv, err := st.String(ltestStatName(cur.ErrKind()))
			if err != nil {
				return nil, err
			}
			cs.push(sv)

		case "alloccount":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			e.allocCount = int64(n)

		case "return":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			if n <= 0 {
				return nil, nil
			}
			if n > cs.top() {
				n = cs.top()
			}
			out := make([]moelua.Value, n)
			copy(out, cs.vals[cs.top()-n:])
			return out, nil

		case "rotate":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			cs.rotate(idx, n)

		case "setfield":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			key, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			target := cs.get(idx)
			val := cs.popOne()
			if err := st.SetField(target, key, val); err != nil {
				return nil, err
			}

		case "seti":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			k, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			target := cs.get(idx)
			val := cs.popOne()
			if err := st.SetIndexInt(target, int64(k), val); err != nil {
				return nil, err
			}

		case "setglobal":
			name, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			val := cs.popOne()
			if err := st.SetGlobal(name, val); err != nil {
				return nil, err
			}

		case "sethook":
			mask, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			count, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			scpt, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			e.setHookAux(st, moelua.HookMask(mask), count, scpt)

		case "setmetatable":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			target := cs.get(idx)
			mtVal := cs.popOne()
			var mt moelua.Table
			if !mtVal.IsNoneOrNil() {
				var ok bool
				mt, ok = st.TableOf(mtVal)
				if !ok {
					return nil, st.RaiseError("table expected")
				}
			}
			if err := st.SetMetatable(target, mt); err != nil {
				return nil, err
			}

		case "settable":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			target := cs.get(idx)
			val := cs.popOne()
			key := cs.popOne()
			if err := st.SetIndex(target, key, val); err != nil {
				return nil, err
			}

		case "settop":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			prevTop := cs.top()
			cs.setTop(n)
			if cs.top() < prevTop {
				if err := st.CloseSlot(cs.top() + 1); err != nil {
					return nil, err
				}
			}

		case "testudata":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			tname, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			_, ok := st.TestUserdata[any](cs.get(idx), tname)
			if !ok {
				_, ok = st.TestUserdata[[]byte](cs.get(idx), tname)
			}
			cs.push(moelua.Bool(ok))

		case "error":
			return nil, st.RaiseValue(cs.popOne())

		case "abort":
			return nil, st.RaiseError("abort reached in runC")

		case "throw":
			return nil, st.Errorf("C++")

		case "tobool":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.Bool(cs.get(idx).ToBool()))

		case "tocfunction":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			v := cs.get(idx)
			if gf, ok := st.ToGoFunc(v); ok {
				if _, _, hasUV := st.GetUpvalue(v, 1); !hasUV {
					cs.push(v)
				} else {
					nf, err := st.NewFunc("tocfunction", gf)
					if err != nil {
						return nil, err
					}
					cs.push(nf)
				}
			} else {
				cs.push(moelua.Nil())
			}

		case "tointeger":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, _ := st.ToInteger(cs.get(idx))
			cs.push(moelua.Int(n))

		case "tonumber":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			f, _ := st.ToNumber(cs.get(idx))
			cs.push(moelua.Float(f))

		case "topointer":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			cs.push(moelua.LightUserdata(st.ToPointer(cs.get(idx))))

		case "touserdata":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			v := cs.get(idx)
			if addr, ok := v.LightUserdata(); ok {
				cs.push(moelua.LightUserdata(addr))
			} else if v.IsUserdata() {
				cs.push(moelua.LightUserdata(st.ToPointer(v)))
			} else {
				cs.push(moelua.LightUserdata(0))
			}

		case "tostring":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			sv, _, ok, err := st.CoerceString(cs.get(idx))
			if err != nil {
				return nil, err
			}
			if !ok {
				cs.push(moelua.Nil())
			} else {
				// Update stack slot when coercing number -> string (matching lua_tolstring).
				if a := cs.absIndex(idx); a >= 1 && a <= cs.top() {
					cs.setAt(a, sv)
				}
				cs.push(sv)
			}

		case "Ltolstring":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			sv, err := st.ToStringMeta(cs.get(idx))
			if err != nil {
				return nil, err
			}
			cs.push(sv)

		case "type":
			idx, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			v, err := st.String(cs.get(idx).TypeName())
			if err != nil {
				return nil, err
			}
			cs.push(v)

		case "xmove":
			fIdx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			tIdx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			fromStk := cs
			if fIdx != 0 {
				fth, ok := st.ThreadOf(cs.get(fIdx))
				if !ok {
					return nil, st.RaiseError("source thread expected")
				}
				fromStk = e.threadStack(st, fth)
			}
			toStk := cs
			if tIdx != 0 {
				tth, ok := st.ThreadOf(cs.get(tIdx))
				if !ok {
					return nil, st.RaiseError("dest thread expected")
				}
				toStk = e.threadStack(st, tth)
			}
			if n == 0 {
				n = fromStk.top()
			}
			if n > fromStk.top() {
				n = fromStk.top()
			}
			moved := make([]moelua.Value, n)
			for i := n - 1; i >= 0; i-- {
				moved[i] = fromStk.popOne()
			}
			for _, mv := range moved {
				toStk.push(mv)
			}

		case "isyieldable":
			idx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			th, ok := st.ThreadOf(cs.get(idx))
			if !ok {
				return nil, st.RaiseError("thread expected")
			}
			cs.push(moelua.Bool(th.IsYieldable()))

		case "yield":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			yvals := make([]moelua.Value, n)
			for i := n - 1; i >= 0; i-- {
				yvals[i] = cs.popOne()
			}
			return st.Yield(yvals...)

		case "yieldk":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			kIdx, err := p.getIndex(st, cs)
			if err != nil {
				return nil, err
			}
			contScript, _ := st.ToString(cs.get(kIdx))
			yvals := make([]moelua.Value, n)
			for i := n - 1; i >= 0; i-- {
				yvals[i] = cs.popOne()
			}
			saved := append([]moelua.Value(nil), cs.vals...)
			pins := pinAll(st, saved)
			cont := func(cst *moelua.State, stKind moelua.ErrorKind, rargs []moelua.Value) ([]moelua.Value, error) {
				defer releaseAll(pins)
				return e.makeContFunc(saved, kIdx, contScript, -1, false)(cst, stKind, rargs)
			}
			res, err := st.YieldCont(yvals, cont)
			if !errors.Is(err, moelua.ErrYielded) {
				releaseAll(pins)
			}
			return res, err

		case "toclose":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			slot := cs.absIndex(n)
			if err := st.ToClose(slot, cs.get(slot)); err != nil {
				return nil, err
			}

		case "closeslot":
			n, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			slot := cs.absIndex(n)
			if err := st.CloseSlot(slot); err != nil {
				return nil, err
			}
			if slot >= 1 && slot <= cs.top() {
				cs.setAt(slot, moelua.Nil())
			}

		case "argerror":
			arg, err := p.getNum(st, cs)
			if err != nil {
				return nil, err
			}
			msg, err := p.getString(st)
			if err != nil {
				return nil, err
			}
			return nil, st.ArgError(arg, msg)

		default:
			return nil, st.Errorf("unknown instruction %s", inst)
		}
	}
}

func pushResults(cs *cStack, res []moelua.Value, nres int) {
	if nres < 0 {
		for _, v := range res {
			cs.push(v)
		}
		return
	}
	for i := range nres {
		if i < len(res) {
			cs.push(res[i])
		} else {
			cs.push(moelua.Nil())
		}
	}
}

func errValue(st *moelua.State, err error) moelua.Value {
	if le, ok := errors.AsType[*moelua.LuaError](err); ok {
		return le.Val
	}
	v, serr := st.String(err.Error())
	if serr != nil {
		return moelua.Nil()
	}
	return v
}

func singleString(st *moelua.State, str string) ([]moelua.Value, error) {
	v, err := st.String(str)
	if err != nil {
		return nil, err
	}
	return []moelua.Value{v}, nil
}

func pinAll(st *moelua.State, vals []moelua.Value) []moelua.Handle {
	if len(vals) == 0 {
		return nil
	}
	pins := make([]moelua.Handle, len(vals))
	for i, v := range vals {
		pins[i] = st.Pin(v)
	}
	return pins
}

func releaseAll(pins []moelua.Handle) {
	for i := range pins {
		pins[i].Release()
	}
}
