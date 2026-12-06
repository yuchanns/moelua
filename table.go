package moelua

import (
	"fmt"
	"iter"

	"github.com/yuchanns/moelua/vm"
)

// Reference constants matching PUC-Rio lauxlib.h (LUA_NOREF / LUA_REFNIL).
const (
	NoRef  = -2
	RefNil = -1
)

// FuncEntry describes one named Go function registered into a library table via SetFuncs / NewLib
// (matching PUC-Rio luaL_Reg). When Func is nil, Lua boolean false is stored as a placeholder.
type FuncEntry struct {
	Name string
	Func GoFunc
}

// GetGlobal retrieves _ENV[name] honoring __index metamethods (matching PUC-Rio lua_getglobal).
// For raw global-table access without metamethods, use s.Globals().GetString(name).
func (s *State) GetGlobal(name string) (Value, error) {
	v, err := s.vm.GetGlobalMM(name)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return v, nil
}

// SetGlobal assigns _ENV[name] = val honoring __newindex metamethods (matching PUC-Rio lua_setglobal).
// For raw global-table assignment without metamethods, use s.Globals().SetString(name, val).
func (s *State) SetGlobal(name string, val Value) error {
	if err := s.vm.SetGlobalMM(name, val); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// Index evaluates target[key] honoring __index metamethods (matching lua_gettable).
func (s *State) Index(target, key Value) (Value, error) {
	v, err := s.vm.TableGet(target, key)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return v, nil
}

// SetIndex evaluates target[key] = val honoring __newindex metamethods (matching lua_settable).
func (s *State) SetIndex(target, key, val Value) error {
	if err := s.vm.TableSet(target, key, val); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// Field evaluates target[key] honoring __index metamethods (matching lua_getfield).
func (s *State) Field(target Value, key string) (Value, error) {
	v, err := s.vm.TableGetStr(target, key)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return v, nil
}

// SetField evaluates target[key] = val honoring __newindex metamethods (matching lua_setfield).
func (s *State) SetField(target Value, key string, val Value) error {
	if err := s.vm.TableSetStr(target, key, val); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// IndexInt evaluates target[idx] honoring __index metamethods (matching lua_geti).
func (s *State) IndexInt(target Value, idx int64) (Value, error) {
	v, err := s.vm.TableGetInt(target, idx)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return v, nil
}

// SetIndexInt evaluates target[idx] = val honoring __newindex metamethods (matching lua_seti).
func (s *State) SetIndexInt(target Value, idx int64, val Value) error {
	if err := s.vm.TableSetInt(target, idx, val); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// GetPtr returns rawget(t, LightUserdata(id)) (matching lua_rawgetp).
func (t *Table) GetPtr(id uintptr) Value {
	return t.raw.RawGet(t.state.vm, LightUserdata(id))
}

// SetPtr performs rawset(t, LightUserdata(id), val) with GC write barrier (matching lua_rawsetp).
func (t *Table) SetPtr(id uintptr, val Value) error {
	return t.Set(LightUserdata(id), val)
}

// All returns a Go 1.27 iter.Seq2 iterator over all raw (key, value) entries in t
// in Lua next() traversal order.
func (t *Table) All() iter.Seq2[Value, Value] {
	return func(yield func(Value, Value) bool) {
		k := Nil()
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

// Seq returns a Go 1.27 iter.Seq2 iterator over sequential 1-based integer entries
// t[1], t[2], ... until the first nil entry (matching raw ipairs).
func (t *Table) Seq() iter.Seq2[int64, Value] {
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

// Ref creates and returns a unique integer reference in t for v (matching Lua 5.5.1 luaL_ref).
// Returns RefNil if v is nil or none. Uses t[1] as the freelist head, matching PUC-Rio Lua 5.5
// lauxlib.c (safe on both Registry() where registry[1] is pre-reserved and on ordinary tables).
func (t *Table) Ref(v Value) (int, error) {
	if v.IsNoneOrNil() {
		return RefNil, nil
	}
	mark := t.state.vm.PinTempMark()
	defer t.state.vm.UnpinTemp(mark)
	t.state.vm.PinTemp(vm.TableValue(t.raw))
	t.state.vm.PinTemp(v)

	var ref int
	head := t.GetInt(1)
	if head.IsNumber() {
		if n, ok := head.Int(); ok {
			ref = int(n)
		}
	} else {
		ref = 0
		if err := t.SetInt(1, Int(0)); err != nil {
			return NoRef, err
		}
	}
	if ref != 0 {
		nextFree := t.GetInt(int64(ref))
		if err := t.SetInt(int64(ref), v); err != nil {
			return NoRef, err
		}
		if err := t.SetInt(1, nextFree); err != nil {
			_ = t.SetInt(int64(ref), nextFree)
			return NoRef, err
		}
		return ref, nil
	}
	ref = int(t.Len()) + 1
	if err := t.SetInt(int64(ref), v); err != nil {
		return NoRef, err
	}
	return ref, nil
}

// Unref releases reference ref in t onto its freelist (matching Lua 5.5.1 luaL_unref).
// Negative refs (NoRef, RefNil) are ignored.
func (t *Table) Unref(ref int) {
	if ref < 0 {
		return
	}
	head := t.GetInt(1)
	if !head.IsNumber() {
		head = Int(0)
	}
	if err := t.SetInt(int64(ref), head); err != nil {
		return
	}
	_ = t.SetInt(1, Int(int64(ref)))
}

// SetFuncs registers all entries into t, binding upvals onto each Go function closure
// (matching PUC-Rio luaL_setfuncs). Entries with Func == nil store Lua false as a placeholder.
func (t *Table) SetFuncs(entries []FuncEntry, upvals ...Value) error {
	s := t.state
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(vm.TableValue(t.raw))
	for _, uv := range upvals {
		s.vm.PinTemp(uv)
	}
	for _, e := range entries {
		if e.Name == "" {
			continue
		}
		if e.Func == nil {
			if err := t.SetString(e.Name, Bool(false)); err != nil {
				return err
			}
			continue
		}
		fnVal, err := s.NewFunc(e.Name, e.Func, upvals...)
		if err != nil {
			return err
		}
		if err := t.SetString(e.Name, fnVal); err != nil {
			return err
		}
	}
	return nil
}

// NewLib allocates a new library table and populates it with entries and shared upvals
// (matching luaL_newlib).
func (s *State) NewLib(entries []FuncEntry, upvals ...Value) (*Table, error) {
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	for _, uv := range upvals {
		s.vm.PinTemp(uv)
	}
	t, err := s.NewTable(0, len(entries))
	if err != nil {
		return nil, err
	}
	s.vm.PinTemp(vm.TableValue(t.raw))
	if err := t.SetFuncs(entries, upvals...); err != nil {
		return nil, err
	}
	return t, nil
}

// GetSubTable returns t[fname] if it is already a table (with existed == true), or creates a new
// empty table, assigns t[fname] = sub, and returns (sub, false, nil) (matching luaL_getsubtable).
func (t *Table) GetSubTable(fname string) (*Table, bool, error) {
	s := t.state
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(vm.TableValue(t.raw))

	v, err := s.Field(t.Value(), fname)
	if err != nil {
		return nil, false, err
	}
	if v.IsTable() {
		return s.TableOf(v), true, nil
	}
	sub, err := s.NewTable(0, 4)
	if err != nil {
		return nil, false, err
	}
	s.vm.PinTemp(vm.TableValue(sub.raw))
	if err := s.SetField(t.Value(), fname, sub.Value()); err != nil {
		return nil, false, err
	}
	return sub, false, nil
}

func resolveNumUserValues(nuvalue []int) int {
	if len(nuvalue) == 0 {
		return 1 // Lua 5.5 lua_newuserdata default
	}
	if nuvalue[0] < 0 {
		return 0
	}
	return nuvalue[0]
}

// NewUserdata creates a full Lua userdata carrying arbitrary Go data with optional
// user-value slot count (defaults to 1 when nuvalue is omitted, matching lua_newuserdata;
// pass 0 for zero user values), checking memory controls.
func (s *State) NewUserdata(data any, nuvalue ...int) (Value, error) {
	u, err := s.vm.TryNewUserdata(data, resolveNumUserValues(nuvalue))
	if err != nil {
		return Nil(), s.wrapError(err, ErrMem)
	}
	return u, nil
}

// NewUserdataBytes creates a full Lua userdata backed by a contiguous size-byte Arena block
// (zero GoRefs entries, noscan Arena) with optional user-value slot count (defaults to 1).
// Access the byte slice later via s.Userdata[[]byte](u).
func (s *State) NewUserdataBytes(size int, nuvalue ...int) (Value, []byte, error) {
	u, buf, err := s.vm.TryNewUserdataBytes(size, resolveNumUserValues(nuvalue))
	if err != nil {
		return Nil(), nil, s.wrapError(err, ErrMem)
	}
	return u, buf, nil
}

// UserValueCount returns the number of Lua user-value slots attached to full userdata u (0 otherwise).
func (s *State) UserValueCount(u Value) int {
	if !u.IsUserdata() {
		return 0
	}
	return len(s.vm.UserdataUValues(s.vm.AsUserdata(u)))
}

// GetUserValue returns the 1-based n-th Lua user value associated with full userdata u
// (matching lua_getiuservalue). Returns (Nil(), false) if u is not a full userdata or n is out of range.
func (s *State) GetUserValue(u Value, n int) (Value, bool) {
	if !u.IsUserdata() || n < 1 {
		return Nil(), false
	}
	uvals := s.vm.UserdataUValues(s.vm.AsUserdata(u))
	if n > len(uvals) {
		return Nil(), false
	}
	return uvals[n-1], true
}

// SetUserValue updates the 1-based n-th Lua user value of full userdata u with a GC write barrier
// (matching lua_setiuservalue). Returns false if u is not a full userdata or n is out of range.
func (s *State) SetUserValue(u Value, n int, val Value) bool {
	if !u.IsUserdata() || n < 1 {
		return false
	}
	ud := s.vm.AsUserdata(u)
	uvals := s.vm.UserdataUValues(ud)
	if n > len(uvals) {
		return false
	}
	s.vm.SetUserdataUValue(ud, n-1, val)
	return true
}

// SetMetatableByName attaches the named registry metatable tname (previously created via
// NewMetatable) to v (matching PUC-Rio luaL_setmetatable).
func (s *State) SetMetatableByName(v Value, tname string) error {
	mt := s.GetMetatableByName(tname)
	if mt == nil {
		return s.RaiseError(fmt.Sprintf("metatable '%s' not found", tname))
	}
	return s.SetMetatable(v, mt)
}

// TestUserdata checks whether v is a full userdata whose metatable matches registry[tname]
// and whose Go payload is assignable to T (matching PUC-Rio luaL_testudata, Go 1.27 generic method).
func (s *State) TestUserdata[T any](v Value, tname string) (T, bool) {
	var zero T
	if !v.IsUserdata() {
		return zero, false
	}
	expected := s.GetMetatableByName(tname)
	if expected == nil {
		return zero, false
	}
	if actual := s.vm.GetMetatableOf(v); actual == nil || actual != expected.raw {
		return zero, false
	}
	return s.vm.UserdataData[T](s.vm.AsUserdata(v))
}

// CheckUserdata verifies that 1-based argument narg in args is a full userdata carrying
// registry metatable tname and a payload assignable to T (matching luaL_checkudata, Go 1.27 generic method).
func (s *State) CheckUserdata[T any](args []Value, narg int, tname string) (T, error) {
	var zero T
	v, ok := argAt(args, narg)
	if !ok {
		return zero, s.typeErrorWithVal(narg, tname, None())
	}
	data, ok := s.TestUserdata[T](v, tname)
	if !ok {
		return zero, s.typeErrorWithVal(narg, tname, v)
	}
	return data, nil
}
