package moelua

import (
	"fmt"
	"iter"
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

// FuncEntry describes a single function or placeholder entry registered by Table.SetFuncs
// or State.NewLib (matching PUC-Rio luaL_Reg). When Func1 is non-nil, the zero-allocation
// single-return fast path is used; when both Func and Func1 are nil, false is stored.
type FuncEntry struct {
	Name  string
	Func  GoFunc
	Func1 GoFunc1
}

// Table is a 16-byte value-type handle referencing a Lua table inside its owning State.
// A zero Table{} represents the absence of a table (e.g. SetMetatable(v, Table{}) clears it).
type Table struct {
	s   *State
	ref uint32
}

const (
	_ = uint(16 - unsafe.Sizeof(Table{}))
	_ = uint(unsafe.Sizeof(Table{}) - 16)
)

// IsZero reports whether t is the zero Table value.
func (t Table) IsZero() bool { return t.s == nil || t.ref == 0 }

func (t Table) raw() *vm.Table {
	if t.s == nil || t.ref == 0 {
		return nil
	}
	return t.s.vm.TableByRef(t.ref)
}

// Value returns the underlying Lua table Value (or Nil() if zero).
func (t Table) Value() Value {
	if t.ref == 0 {
		return vm.NilValue()
	}
	return vm.TableRefValue(t.ref)
}

// NewTable allocates a new Lua table with sequence and record capacity hints
// (matching lua_createtable).
func (s *State) NewTable(nseq, nrec int) (Table, error) {
	raw, err := s.vm.TryNewTable(nseq, nrec)
	if err != nil {
		return Table{}, s.notifyPanic(err)
	}
	return Table{s: s, ref: raw.SelfRef()}, nil
}

// NewLib creates a new table sized for entries and populates it via SetFuncs
// (matching lauxlib.h:luaL_newlib).
func (s *State) NewLib(entries []FuncEntry, upvals ...Value) (Table, error) {
	raw, err := s.vm.NewLib(convertFuncEntries(entries), upvals...)
	if err != nil {
		return Table{}, s.notifyPanic(err)
	}
	return Table{s: s, ref: raw.SelfRef()}, nil
}

// TableOf extracts a value-type Table handle if v is a Lua table.
func (s *State) TableOf(v Value) (Table, bool) {
	if !v.IsTable() {
		return Table{}, false
	}
	return Table{s: s, ref: vm.ValueRef(v)}, true
}

// Globals returns this State's global environment table (_G / LUA_RIDX_GLOBALS).
func (s *State) Globals() Table {
	env := s.vm.GlobalEnv()
	if env == nil {
		return Table{}
	}
	return Table{s: s, ref: env.SelfRef()}
}

// Registry returns this State's Lua registry table (LUA_REGISTRYINDEX).
func (s *State) Registry() Table {
	reg := s.vm.Registry()
	if reg == nil {
		return Table{}
	}
	return Table{s: s, ref: reg.SelfRef()}
}

// NewMetatable creates and registers a named metatable in registry[name] with __name = name
// (matching lauxlib.c:luaL_newmetatable). If already registered, returns (existing, false, nil).
func (s *State) NewMetatable(name string) (Table, bool, error) {
	mt, created, err := s.vm.NewMetatable(name)
	if err != nil || mt == nil {
		return Table{}, false, s.notifyPanic(err)
	}
	return Table{s: s, ref: mt.SelfRef()}, created, nil
}

// GetMetatable returns the metatable of v (table, userdata, string, or primitive type),
// matching lua_getmetatable.
func (s *State) GetMetatable(v Value) (Table, bool) {
	mt := s.vm.GetMetatableOf(v)
	if mt == nil {
		return Table{}, false
	}
	return Table{s: s, ref: mt.SelfRef()}, true
}

// GetMetatableByName retrieves the named metatable registered in registry[name]
// (matching luaL_getmetatable).
func (s *State) GetMetatableByName(name string) (Table, bool) {
	mt := s.vm.GetMetatableByName(name)
	if mt == nil {
		return Table{}, false
	}
	return Table{s: s, ref: mt.SelfRef()}, true
}

// SetMetatable sets the metatable of v (table, userdata, string, or primitive type).
// Passing a zero Table{} clears the metatable (matching lua_setmetatable).
func (s *State) SetMetatable(v Value, mt Table) error {
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(v)
	var rawMT *vm.Table
	if !mt.IsZero() {
		if mt.s != s {
			return s.notifyPanic(fmt.Errorf("moelua: metatable belongs to another State"))
		}
		rawMT = s.vm.TableByRef(mt.ref)
		s.vm.PinTemp(vm.TableValue(rawMT))
	}
	s.vm.SetMetatableOf(v, rawMT)
	return s.notifyPanic(s.vm.ConsumeMemErr())
}

// SetMetatableByName assigns registry[tname] as v's metatable (matching luaL_setmetatable).
func (s *State) SetMetatableByName(v Value, tname string) error {
	return s.notifyPanic(s.vm.SetMetatableByName(v, tname))
}

// GetMetafield looks up raw field event in v's metatable (matching lauxlib.c:luaL_getmetafield).
func (s *State) GetMetafield(v Value, event string) (Value, bool) {
	return s.vm.GetMetafield(v, event)
}

// CallMeta invokes metafield event(v) if present on v's metatable (matching lauxlib.c:luaL_callmeta).
func (s *State) CallMeta(v Value, event string) (Value, bool, error) {
	rv, ok, err := s.vm.CallMeta(v, event)
	return rv, ok, s.notifyPanic(err)
}

// Len returns the raw sequence length (#t without invoking __len).
func (t Table) Len() int64 { return t.raw().Len(&t.s.vm) }

// Get returns rawget(t, key).
func (t Table) Get(key Value) Value { return t.raw().RawGet(&t.s.vm, key) }

// Set performs rawset(t, key, val) with GC write barrier.
func (t Table) Set(key, val Value) error {
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	t.s.vm.PinTemp(key)
	t.s.vm.PinTemp(val)
	return t.s.notifyPanic(t.raw().RawSet(&t.s.vm, key, val))
}

// GetInt returns rawget(t, i).
func (t Table) GetInt(i int64) Value { return t.raw().RawGetInt(&t.s.vm, i) }

// SetInt performs rawset(t, i, val) with GC write barrier.
func (t Table) SetInt(i int64, val Value) error {
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	t.s.vm.PinTemp(val)
	t.raw().RawSetInt(&t.s.vm, i, val)
	return t.s.notifyPanic(t.s.vm.ConsumeMemErr())
}

// GetString returns rawget(t, key).
func (t Table) GetString(key string) Value { return t.raw().RawGetGoString(&t.s.vm, key) }

// SetString performs rawset(t, key, val) with GC write barrier.
func (t Table) SetString(key string, val Value) error {
	if val.IsNoneOrNil() {
		t.raw().RawDeleteGoString(&t.s.vm, key)
		return t.s.notifyPanic(t.s.vm.ConsumeMemErr())
	}
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(val)
	t.s.vm.PinTemp(t.Value())
	ls, err := t.s.vm.TryIntern(key)
	if err != nil {
		return t.s.notifyPanic(err)
	}
	t.s.vm.PinTemp(vm.StringValue(ls))
	t.raw().RawSetStr(&t.s.vm, ls, val)
	return t.s.notifyPanic(t.s.vm.ConsumeMemErr())
}

// GetPtr reads rawget(t, LightUserdata(id)) without invoking metamethods (matching lua_rawgetp).
func (t Table) GetPtr(id uintptr) Value { return t.raw().RawGetPtrID(&t.s.vm, id) }

// SetPtr writes rawset(t, LightUserdata(id), val) with GC write barrier (matching lua_rawsetp).
func (t Table) SetPtr(id uintptr, val Value) error {
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	t.s.vm.PinTemp(val)
	return t.s.notifyPanic(t.raw().RawSetPtrID(&t.s.vm, id, val))
}

// Metatable returns t's metatable, or (Table{}, false) if none is set.
func (t Table) Metatable() (Table, bool) {
	mt := t.raw().Metatable(&t.s.vm)
	if mt == nil {
		return Table{}, false
	}
	return Table{s: t.s, ref: mt.SelfRef()}, true
}

// SetMetatable sets or clears (when mt is zero) t's metatable.
func (t Table) SetMetatable(mt Table) error { return t.s.SetMetatable(t.Value(), mt) }

// Next returns the next (key, value) pair after key in t (matching lua_next).
// Pass Nil() to begin traversal. When exhausted, ok is false and err is nil.
func (t Table) Next(key Value) (nextKey, nextVal Value, ok bool, err error) {
	nk, nv, err := t.raw().Next(&t.s.vm, key)
	if err != nil {
		return vm.NilValue(), vm.NilValue(), false, t.s.notifyPanic(err)
	}
	if nk.IsNil() {
		return vm.NilValue(), vm.NilValue(), false, nil
	}
	return nk, nv, true, nil
}

// All returns a Go 1.27 iterator over all raw (key, value) entries of t in lua_next order.
func (t Table) All() iter.Seq2[Value, Value] {
	return func(yield func(Value, Value) bool) {
		k := vm.NilValue()
		for {
			nk, nv, ok, err := t.Next(k)
			if err != nil || !ok {
				return
			}
			if !yield(nk, nv) {
				return
			}
			k = nk
		}
	}
}

// Seq returns a Go 1.27 iterator over consecutive 1-based raw integer entries t[1], t[2], ...
// stopping at the first nil entry.
func (t Table) Seq() iter.Seq2[int64, Value] {
	return func(yield func(int64, Value) bool) {
		for i := int64(1); ; i++ {
			v := t.GetInt(i)
			if v.IsNil() {
				return
			}
			if !yield(i, v) {
				return
			}
		}
	}
}

// Ref stores v in t using Lua 5.5.1's t[1] freelist (matching lauxlib.c:luaL_ref).
// Returns RefNil (-1) if v is nil.
func (t Table) Ref(v Value) (int, error) {
	ref, err := t.s.vm.TableRef(t.raw(), v)
	return ref, t.s.notifyPanic(err)
}

// Unref releases ref from t back onto Lua 5.5.1's t[1] freelist (matching lauxlib.c:luaL_unref).
func (t Table) Unref(ref int) { t.s.vm.TableUnref(t.raw(), ref) }

// GetSubTable ensures t[fname] is a table, creating and assigning an empty table if absent
// (matching lauxlib.c:luaL_getsubtable).
func (t Table) GetSubTable(fname string) (Table, bool, error) {
	sub, existed, err := t.s.vm.GetSubTable(t.raw(), fname)
	if err != nil || sub == nil {
		return Table{}, false, t.s.notifyPanic(err)
	}
	return Table{s: t.s, ref: sub.SelfRef()}, existed, nil
}

// SetFuncs registers all entries into t, binding upvals (up to 255) to each function
// (matching lauxlib.c:luaL_setfuncs).
func (t Table) SetFuncs(entries []FuncEntry, upvals ...Value) error {
	return t.s.notifyPanic(t.s.vm.SetFuncs(t.raw(), convertFuncEntries(entries), upvals...))
}

func convertFuncEntries(entries []FuncEntry) []vm.FuncEntry {
	out := make([]vm.FuncEntry, len(entries))
	for i, e := range entries {
		var fn func(*vm.State, []vm.Value) ([]vm.Value, error)
		var fn1 func(*vm.State, []vm.Value) (vm.Value, error)
		if e.Func1 != nil {
			f1 := e.Func1
			fn1 = func(raw *vm.State, args []vm.Value) (vm.Value, error) {
				return f1(fromVM(raw), args)
			}
		} else if e.Func != nil {
			f := e.Func
			fn = func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
				return f(fromVM(raw), args)
			}
		}
		out[i] = vm.FuncEntry{Name: e.Name, Func: fn, Func1: fn1}
	}
	return out
}
