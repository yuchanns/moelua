package moelua

import (
	"fmt"
	"iter"
	"unsafe"

	"github.com/yuchanns/moelua/vm"
)

// FuncEntry describes a single function or placeholder entry registered by Table.SetFuncs
// (matching PUC-Rio luaL_Reg). When Func1 is non-nil, the zero-allocation single-return
// fast path is used; when both Func and Func1 are nil, false is stored as a placeholder.
type FuncEntry struct {
	Name  string
	Func  GoFunc
	Func1 GoFunc1
}

// Table is a 16-byte value-type handle referencing a Lua table inside its owning State.
// A zero Table represents the absence of a table (for example, passing Table{} to
// SetMetatable clears a metatable).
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

// Value returns the underlying Lua table Value (or Nil() if t is zero).
func (t Table) Value() Value {
	if t.ref == 0 {
		return vm.NilValue()
	}
	return vm.TableRefValue(t.ref)
}

// Raw returns the underlying *vm.Table for low-level integration (or nil if zero).
func (t Table) Raw() *vm.Table { return t.raw() }

// NewTable allocates a new Lua table with sequence and record capacity hints
// (matching lua_createtable).
func (s *State) NewTable(nseq, nrec int) (Table, error) {
	raw, err := s.vm.TryNewTable(nseq, nrec)
	if err != nil {
		return Table{}, err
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

// NewMetatable creates and registers a named metatable in the registry (matching
// luaL_newmetatable). If already registered, returns (existing, false, nil); otherwise
// allocates a new table with __name = name, stores registry[name] = mt, and returns
// (mt, true, nil).
func (s *State) NewMetatable(name string) (Table, bool, error) {
	key, err := s.vm.TryIntern(name)
	if err != nil {
		return Table{}, false, err
	}
	reg := s.vm.Registry()
	if existing := reg.RawGetStr(&s.vm, key); existing.IsTable() {
		return Table{s: s, ref: vm.ValueRef(existing)}, false, nil
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(vm.StringValue(key))
	mt, err := s.vm.TryNewTable(0, 4)
	if err != nil {
		return Table{}, false, err
	}
	s.vm.PinTemp(vm.TableValue(mt))
	nameKey, err := s.vm.TryIntern("__name")
	if err != nil {
		return Table{}, false, err
	}
	s.vm.PinTemp(vm.StringValue(nameKey))
	mt.RawSetStr(&s.vm, nameKey, vm.StringValue(key))
	if err := s.vm.ConsumeMemErr(); err != nil {
		return Table{}, false, err
	}
	reg.RawSetStr(&s.vm, key, vm.TableValue(mt))
	if err := s.vm.ConsumeMemErr(); err != nil {
		return Table{}, false, err
	}
	return Table{s: s, ref: mt.SelfRef()}, true, nil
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

// GetMetatableByName retrieves a named metatable from the registry (matching luaL_getmetatable).
func (s *State) GetMetatableByName(name string) (Table, bool) {
	if existing := s.vm.Registry().RawGetGoString(&s.vm, name); existing.IsTable() {
		return Table{s: s, ref: vm.ValueRef(existing)}, true
	}
	return Table{}, false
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
			return fmt.Errorf("moelua: metatable belongs to another State")
		}
		rawMT = s.vm.TableByRef(mt.ref)
		s.vm.PinTemp(vm.TableValue(rawMT))
	}
	s.vm.SetMetatableOf(v, rawMT)
	return s.vm.ConsumeMemErr()
}

// SetMetatableByName assigns the named registry metatable to v (matching luaL_setmetatable).
// If no table is registered under name, clears v's metatable.
func (s *State) SetMetatableByName(v Value, name string) error {
	mt, _ := s.GetMetatableByName(name)
	return s.SetMetatable(v, mt)
}

// GetMetafield retrieves raw field event from v's metatable, or Nil() if absent
// (matching luaL_getmetafield).
func (s *State) GetMetafield(v Value, event string) Value {
	mt := s.vm.GetMetatableOf(v)
	if mt == nil {
		return vm.NilValue()
	}
	return mt.RawGetGoString(&s.vm, event)
}

// CallMeta invokes event in v's metatable with v if present (matching luaL_callmeta).
func (s *State) CallMeta(v Value, event string) (Value, bool, error) {
	mf := s.GetMetafield(v, event)
	if mf.IsNil() {
		return vm.NilValue(), false, nil
	}
	res, err := s.vm.Call1(mf, v)
	if err != nil {
		return vm.NilValue(), true, err
	}
	return res, true, nil
}

// --- Raw Table Operations ---

// Len returns the raw border length of t without invoking __len (matching lua_rawlen).
func (t Table) Len() int64 {
	return t.raw().Len(&t.s.vm)
}

// Get returns rawget(t, key) (matching lua_rawget).
func (t Table) Get(key Value) Value {
	return t.raw().RawGet(&t.s.vm, key)
}

// Set performs rawset(t, key, val) (matching lua_rawset).
func (t Table) Set(key, val Value) error {
	if val.IsNone() {
		val = vm.NilValue()
	}
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	t.s.vm.PinTemp(key)
	t.s.vm.PinTemp(val)
	if err := t.raw().RawSet(&t.s.vm, key, val); err != nil {
		_ = t.s.vm.ConsumeMemErr()
		return err
	}
	return t.s.vm.ConsumeMemErr()
}

// GetInt returns rawget(t, i) (matching lua_rawgeti).
func (t Table) GetInt(i int64) Value {
	return t.raw().RawGetInt(&t.s.vm, i)
}

// SetInt performs rawset(t, i, val) (matching lua_rawseti).
func (t Table) SetInt(i int64, val Value) error {
	if val.IsNone() {
		val = vm.NilValue()
	}
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	t.s.vm.PinTemp(val)
	t.raw().RawSetInt(&t.s.vm, i, val)
	return t.s.vm.ConsumeMemErr()
}

// GetString returns rawget(t, key) without interning unseen string keys.
func (t Table) GetString(key string) Value {
	return t.raw().RawGetGoString(&t.s.vm, key)
}

// SetString performs rawset(t, key, val) for string key.
func (t Table) SetString(key string, val Value) error {
	if val.IsNoneOrNil() {
		t.raw().RawDeleteGoString(&t.s.vm, key)
		return t.s.vm.ConsumeMemErr()
	}
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(val)
	t.s.vm.PinTemp(t.Value())
	ls, err := t.s.vm.TryIntern(key)
	if err != nil {
		return err
	}
	t.s.vm.PinTemp(vm.StringValue(ls))
	t.raw().RawSetStr(&t.s.vm, ls, val)
	return t.s.vm.ConsumeMemErr()
}

// GetPtr returns rawget(t, LightUserdata(id)) (matching lua_rawgetp).
func (t Table) GetPtr(id uintptr) Value {
	return t.raw().RawGet(&t.s.vm, vm.LightUDAddrValue(id))
}

// SetPtr performs rawset(t, LightUserdata(id), val) (matching lua_rawsetp).
func (t Table) SetPtr(id uintptr, val Value) error {
	return t.Set(vm.LightUDAddrValue(id), val)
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
func (t Table) SetMetatable(mt Table) error {
	return t.s.SetMetatable(t.Value(), mt)
}

// Subtable ensures t[name] is a table (matching luaL_getsubtable).
// If t[name] is already a table, returns (sub, true, nil); otherwise creates a new table,
// assigns t[name] = sub (honoring __newindex), and returns (sub, false, nil).
func (t Table) Subtable(name string) (Table, bool, error) {
	v, err := t.s.Field(t.Value(), name)
	if err != nil {
		return Table{}, false, err
	}
	if v.IsTable() {
		return Table{s: t.s, ref: vm.ValueRef(v)}, true, nil
	}
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	sub, err := t.s.NewTable(0, 4)
	if err != nil {
		return Table{}, false, err
	}
	t.s.vm.PinTemp(sub.Value())
	if err := t.s.SetField(t.Value(), name, sub.Value()); err != nil {
		return Table{}, false, err
	}
	return sub, false, nil
}

// SetFuncs registers all entries in funcs onto t, binding shared upvals to each function
// closure (matching luaL_setfuncs). Entries with both Func and Func1 nil store false.
func (t Table) SetFuncs(funcs []FuncEntry, upvals ...Value) error {
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	for _, uv := range upvals {
		t.s.vm.PinTemp(uv)
	}
	for _, e := range funcs {
		var val Value
		var err error
		switch {
		case e.Func1 != nil:
			val, err = t.s.NewFunc1(e.Name, e.Func1, upvals...)
		case e.Func != nil:
			val, err = t.s.NewFunc(e.Name, e.Func, upvals...)
		default:
			val = vm.FalseValue()
		}
		if err != nil {
			return err
		}
		t.s.vm.PinTemp(val)
		if err := t.s.SetField(t.Value(), e.Name, val); err != nil {
			return err
		}
	}
	return nil
}

// NewLib creates a new table pre-sized for entries and registers all entries onto it
// with optional shared upvals (matching luaL_newlib).
func (s *State) NewLib(entries []FuncEntry, upvals ...Value) (Table, error) {
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	for _, uv := range upvals {
		s.vm.PinTemp(uv)
	}
	tbl, err := s.NewTable(0, len(entries))
	if err != nil {
		return Table{}, err
	}
	s.vm.PinTemp(tbl.Value())
	if err := tbl.SetFuncs(entries, upvals...); err != nil {
		return Table{}, err
	}
	return tbl, nil
}

// Ref creates a unique integer reference to v in t (matching Lua 5.5 luaL_ref using t[1]
// as the free-list head). Returns (RefNil, nil) when v is nil or none.
func (t Table) Ref(v Value) (int, error) {
	if v.IsNoneOrNil() {
		return RefNil, nil
	}
	mark := t.s.vm.PinTempMark()
	defer t.s.vm.UnpinTemp(mark)
	t.s.vm.PinTemp(t.Value())
	t.s.vm.PinTemp(v)

	var ref int
	head := t.GetInt(1)
	if iv, ok := head.ToInt(); ok {
		ref = int(iv)
	} else {
		ref = 0
		if err := t.SetInt(1, vm.IntValue(0)); err != nil {
			return NoRef, err
		}
	}
	if ref != 0 {
		nextFree := t.GetInt(int64(ref))
		if err := t.SetInt(1, nextFree); err != nil {
			return NoRef, err
		}
	} else {
		ref = int(t.Len()) + 1
	}
	if err := t.SetInt(int64(ref), v); err != nil {
		return NoRef, err
	}
	return ref, nil
}

// Unref releases integer reference ref previously created by t.Ref (matching Lua 5.5 luaL_unref).
func (t Table) Unref(ref int) {
	if ref < 0 {
		return
	}
	head := t.GetInt(1)
	_ = t.SetInt(int64(ref), head)
	_ = t.SetInt(1, vm.IntValue(int64(ref)))
}

// Next returns the next (key, value) pair after key in t, matching Lua next(t, key).
// Pass Nil() for key to start iteration.
func (t Table) Next(key Value) (nextKey, nextVal Value, ok bool, err error) {
	nk, nv, err := t.raw().Next(&t.s.vm, key)
	if err != nil {
		return vm.NilValue(), vm.NilValue(), false, err
	}
	if nk.IsNil() {
		return vm.NilValue(), vm.NilValue(), false, nil
	}
	return nk, nv, true, nil
}

// All returns a Go range iterator over all raw (key, value) pairs in t in Lua next() order.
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

// Seq returns a Go range iterator over the raw integer sequence 1, 2, ... of t,
// stopping at the first nil entry (matching raw ipairs).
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
