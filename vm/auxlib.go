package vm

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

// Lua 5.5.1 auxiliary library constants (lauxlib.h).
const (
	NoRef               = -2 // LUA_NOREF
	RefNil              = -1 // LUA_REFNIL
	FileHandleMetatable = "FILE*"
)

// ArithOp identifies one of the 14 Lua 5.5.1 arithmetic / bitwise operators (lua.h: LUA_OP*).
type ArithOp uint8

const (
	OpAdd ArithOp = iota
	OpSub
	OpMul
	OpMod
	OpPow
	OpDiv
	OpIDiv
	OpBAnd
	OpBOr
	OpBXor
	OpShl
	OpShr
	OpUnm
	OpBNot
)

// CompareOp identifies one of the 3 Lua 5.5.1 comparison operators (lua.h: LUA_OP*).
type CompareOp uint8

const (
	CompareEQ CompareOp = iota
	CompareLT
	CompareLE
)

// LoadMode controls which chunk formats are accepted by Load* helpers (lua_load / luaL_load*).
type LoadMode string

const (
	LoadModeAny    LoadMode = "bt"
	LoadModeBinary LoadMode = "b"
	LoadModeText   LoadMode = "t"
)

// FuncEntry describes a single Go function entry for SetFuncs / NewLib (matching luaL_Reg).
// When both Func and Func1 are nil, SetFuncs sets the field to false (matching C NULL placeholder).
// When Func1 is non-nil, the registered function uses the zero-alloc single-return fast path.
type FuncEntry struct {
	Name  string
	Func  func(s *State, args []Value) ([]Value, error)
	Func1 func(s *State, args []Value) (Value, error)
}

// ChunkID formats a chunk source name identically to PUC-Rio lobject.c:luaO_chunkid.
func ChunkID(source string) string {
	return luastdlib.ChunkID(source)
}

// CutAtNUL truncates str at the first NUL byte, matching C string boundaries.
func CutAtNUL(str string) string {
	if i := strings.IndexByte(str, 0); i >= 0 {
		return str[:i]
	}
	return str
}

func argAt(args []Value, narg int) Value {
	if narg < 1 || narg > len(args) {
		return NoneValue()
	}
	return args[narg-1]
}

// Where returns the "short_src:line: " prefix for the Lua frame at level (0 = current frame,
// 1 = immediate caller), or "" if that frame is not a Lua frame with valid line info
// (matching PUC-Rio lauxlib.c:luaL_where).
func (s *State) Where(level int) string {
	if level < 0 {
		return ""
	}
	cur := s.cur()
	if cur == nil || cur.nframe == 0 {
		return ""
	}
	var idx int
	if s.fastCall.active && s.fastCall.thread == cur.self && s.fastCall.nframe == cur.nframe {
		if level == 0 {
			return ""
		}
		idx = cur.nframe - level
	} else {
		idx = cur.nframe - 1 - level
	}
	if idx < 0 || idx >= cur.nframe {
		return ""
	}
	cf := &cur.framesSlice(s.arena)[idx]
	if cf.kind != frameLua {
		return ""
	}
	cl := s.frameClosure(cf)
	if cl == nil {
		return ""
	}
	p := s.boundProtoOf(cl).proto
	pc := cf.pc
	if !cf.atCurrentPC && pc > 0 {
		pc--
	}
	if line := getFuncLine(p, pc); line > 0 {
		return fmt.Sprintf("%s:%d: ", ChunkID(p.Source), line)
	}
	return ""
}

// Errorf formats a Lua runtime error prefixed with Where(1) (matching luaL_error).
func (s *State) Errorf(format string, args ...any) error {
	return s.auxErrorf(format, args...)
}

// RaiseError raises a string error without adding a Where prefix (matching lua_pushstring + lua_error).
func (s *State) RaiseError(msg string) error {
	ls, err := s.TryIntern(msg)
	if err != nil {
		return err
	}
	return &LuaError{Val: StringValue(ls), Kind: ErrRun, msg: msg, hasMsg: true}
}

// RaiseValue raises an arbitrary Lua Value as a runtime error (matching lua_error).
func (s *State) RaiseValue(val Value) error {
	if val.IsNone() {
		val = NilValue()
	}
	return s.materializeLuaError(&LuaError{Val: val, Kind: ErrRun})
}

// ArgError formats a Lua 5.5.1 bad-argument error, resolving the callee name from the
// active call frame (including extraArgs, ":method" self adjustment, and pushglobalfuncname
// fallback), matching lauxlib.c:luaL_argerror verbatim.
func (s *State) ArgError(narg int, extraMsg string) error {
	cur := s.cur()
	if cur == nil || cur.nframe == 0 {
		return s.auxErrorf("bad argument #%d (%s)", narg, extraMsg)
	}
	var fn Value
	var name, namewhat string
	var extraArgs int
	frames := cur.framesSlice(s.arena)
	if s.fastCall.active && s.fastCall.thread == cur.self && s.fastCall.nframe == cur.nframe {
		fn = s.fastCall.fn
		name, namewhat = s.funcNameFromCallerFrame(&frames[cur.nframe-1])
	} else {
		topIdx := cur.nframe - 1
		cf := &frames[topIdx]
		fn = s.frameFuncValue(cf)
		extraArgs = int(cf.extraArgs)
		name, namewhat = s.funcNameFromCall(cur, topIdx)
	}
	if narg <= extraArgs {
		if namewhat == "" {
			name = "(null)"
		}
		return s.auxErrorf("bad extra argument #%d to '%s' (%s)", narg, name, extraMsg)
	}
	narg -= extraArgs
	if namewhat == "method" {
		narg--
		if narg == 0 {
			return s.auxErrorf("calling '%s' on bad self (%s)", name, extraMsg)
		}
	}
	if namewhat == "" {
		if gname, ok := s.globalFuncName(fn); ok {
			name = gname
		} else {
			name = "?"
		}
	}
	return s.auxErrorf("bad argument #%d to '%s' (%s)", narg, name, extraMsg)
}

// TypeErrorVal raises a Lua 5.5.1 type mismatch error for argument narg holding value v
// (matching lauxlib.c:luaL_typeerror).
func (s *State) TypeErrorVal(narg int, v Value, expected string) error {
	return s.ArgError(narg, fmt.Sprintf("%s expected, got %s", expected, s.objTypeName(v)))
}

// TypeError raises a Lua 5.5.1 type mismatch error for 1-based argument narg in args.
func (s *State) TypeError(args []Value, narg int, expected string) error {
	return s.TypeErrorVal(narg, argAt(args, narg), expected)
}

// ArgCheck raises ArgError(narg, extraMsg) when cond is false (matching luaL_argcheck).
func (s *State) ArgCheck(cond bool, narg int, extraMsg string) error {
	if !cond {
		return s.ArgError(narg, extraMsg)
	}
	return nil
}

// ArgExpected raises TypeError(args, narg, tname) when cond is false (matching luaL_argexpected).
func (s *State) ArgExpected(cond bool, args []Value, narg int, tname string) error {
	if !cond {
		return s.TypeErrorVal(narg, argAt(args, narg), tname)
	}
	return nil
}

// CheckStackMsg ensures space for n additional stack slots, raising a LuaError with msg
// on failure (matching lauxlib.c:luaL_checkstack).
func (s *State) CheckStackMsg(n int, msg string) error {
	fullMsg := "stack overflow"
	if msg != "" {
		fullMsg = "stack overflow (" + msg + ")"
	}
	return s.checkStackErr(n, fullMsg)
}

// strToIntBase converts a string in base [2..36] to int64, polling execution controls
// for long inputs.
func (s *State) strToIntBase(str string, base int) (int64, bool, error) {
	return luastdlib.StrToIntBaseWithCancel(str, base, s.nativeCancelFunc())
}

// strToNum converts a Lua numeral string to int64 or float64 (matching luaO_str2num),
// polling execution controls for long inputs.
func (s *State) strToNum(str string) (iv int64, fv float64, isInt bool, ok bool, err error) {
	return luastdlib.StrToNumWithCancel(str, s.nativeCancelFunc())
}

// coerceFloat converts an int, float, or numeric string Value to float64 (matching lua_tonumberx),
// polling execution controls when parsing long numeral strings.
func (s *State) coerceFloat(v Value) (float64, bool, error) {
	if v.IsFloat() {
		return v.floatVal(), true, nil
	}
	if v.isInt() {
		return float64(v.intVal()), true, nil
	}
	if v.IsString() {
		iv, fv, isInt, ok, err := s.strToNum(s.strOf(v))
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, false, nil
		}
		if isInt {
			return float64(iv), true, nil
		}
		return fv, true, nil
	}
	return 0, false, nil
}

// coerceInt converts an int, exact-integer float, or numeric string Value to int64
// (matching lua_tointegerx), polling execution controls when parsing long numeral strings.
func (s *State) coerceInt(v Value) (int64, bool, error) {
	if v.isInt() {
		return v.intVal(), true, nil
	}
	if v.IsFloat() {
		i, ok := FloatToIntExact(v.floatVal())
		return i, ok, nil
	}
	if v.IsString() {
		iv, fv, isInt, ok, err := s.strToNum(s.strOf(v))
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, false, nil
		}
		if isInt {
			return iv, true, nil
		}
		i, ok := FloatToIntExact(fv)
		return i, ok, nil
	}
	return 0, false, nil
}

// coerceIntKind is like coerceInt, also reporting whether v was a numeric value/string
// without an exact integer representation.
func (s *State) coerceIntKind(v Value) (val int64, ok bool, nonIntNum bool, err error) {
	if v.isInt() {
		return v.intVal(), true, false, nil
	}
	if v.IsFloat() {
		i, iok := FloatToIntExact(v.floatVal())
		return i, iok, !iok, nil
	}
	if v.IsString() {
		iv, fv, isInt, nok, serr := s.strToNum(s.strOf(v))
		if serr != nil {
			return 0, false, false, serr
		}
		if !nok {
			return 0, false, false, nil
		}
		if isInt {
			return iv, true, false, nil
		}
		i, iok := FloatToIntExact(fv)
		return i, iok, !iok, nil
	}
	return 0, false, false, nil
}

// CheckAny verifies that 1-based argument narg is present (even if nil), matching luaL_checkany.
func (s *State) CheckAny(args []Value, narg int) error {
	v := argAt(args, narg)
	if v.IsNone() {
		return s.ArgError(narg, "value expected")
	}
	return nil
}

// CheckType verifies that 1-based argument narg has exact Lua type want, matching luaL_checktype.
func (s *State) CheckType(args []Value, narg int, want ValueType) error {
	v := argAt(args, narg)
	if v.Type() != want {
		return s.TypeErrorVal(narg, v, want.String())
	}
	return nil
}

// CheckString validates 1-based argument narg as a Lua string or number and returns its text
// (matching luaL_checklstring). Note: when v is a Lua string, the returned string views the
// State's Arena directly without copying.
func (s *State) CheckString(args []Value, narg int) (string, error) {
	v := argAt(args, narg)
	if v.IsString() {
		return s.strOf(v), nil
	}
	if v.IsNumber() {
		return s.FormatValue(v), nil
	}
	return "", s.TypeErrorVal(narg, v, "string")
}

// OptString returns def if 1-based argument narg is missing or nil, otherwise CheckString.
func (s *State) OptString(args []Value, narg int, def string) (string, error) {
	v := argAt(args, narg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckString(args, narg)
}

// CheckBytes validates 1-based argument narg as a Lua string or number and returns an owned byte slice.
func (s *State) CheckBytes(args []Value, narg int) ([]byte, error) {
	str, err := s.CheckString(args, narg)
	if err != nil {
		return nil, err
	}
	return []byte(str), nil
}

// OptBytes returns def if 1-based argument narg is missing or nil, otherwise CheckBytes.
func (s *State) OptBytes(args []Value, narg int, def []byte) ([]byte, error) {
	v := argAt(args, narg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckBytes(args, narg)
}

// CheckNumber validates 1-based argument narg as a Lua number (including numeric strings),
// matching luaL_checknumber.
func (s *State) CheckNumber(args []Value, narg int) (float64, error) {
	v := argAt(args, narg)
	f, ok, err := s.coerceFloat(v)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, s.TypeErrorVal(narg, v, "number")
	}
	return f, nil
}

// OptNumber returns def if 1-based argument narg is missing or nil, otherwise CheckNumber.
func (s *State) OptNumber(args []Value, narg int, def float64) (float64, error) {
	v := argAt(args, narg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckNumber(args, narg)
}

// CheckInt validates 1-based argument narg as an exact Lua integer (including integer floats
// and integer strings), matching luaL_checkinteger + interror.
func (s *State) CheckInt(args []Value, narg int) (int64, error) {
	v := argAt(args, narg)
	n, ok, nonInt, err := s.coerceIntKind(v)
	if err != nil {
		return 0, err
	}
	if !ok {
		if nonInt {
			return 0, s.ArgError(narg, "number has no integer representation")
		}
		return 0, s.TypeErrorVal(narg, v, "number")
	}
	return n, nil
}

// OptInt returns def if 1-based argument narg is missing or nil, otherwise CheckInt.
func (s *State) OptInt(args []Value, narg int, def int64) (int64, error) {
	v := argAt(args, narg)
	if v.IsNoneOrNil() {
		return def, nil
	}
	return s.CheckInt(args, narg)
}

// CheckOption validates 1-based argument narg against opts and returns its 0-based index
// (matching lauxlib.c:luaL_checkoption). Pass def == "" when the argument is required.
func (s *State) CheckOption(args []Value, narg int, def string, opts []string) (int, error) {
	var name string
	var err error
	if def != "" {
		name, err = s.OptString(args, narg, def)
	} else {
		name, err = s.CheckString(args, narg)
	}
	if err != nil {
		return 0, err
	}
	name = CutAtNUL(name)
	for i, opt := range opts {
		if opt == name {
			return i, nil
		}
	}
	return 0, s.ArgError(narg, fmt.Sprintf("invalid option '%s'", name))
}

// NewMetatable creates and registers a new named metatable in registry[name] with
// mt.__name = name, returning (mt, true, nil). If registry[name] already exists,
// returns (existing, false, nil) (matching lauxlib.c:luaL_newmetatable).
func (s *State) NewMetatable(name string) (*Table, bool, error) {
	reg := s.registry()
	if existing := reg.RawGetGoString(s, name); !existing.IsNil() {
		if existing.IsTable() {
			return s.asTable(existing), false, nil
		}
		return nil, false, nil
	}
	mt, err := s.TryNewTable(0, 2)
	if err != nil {
		return nil, false, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(TableValue(mt))

	nameLS, err := s.TryIntern(name)
	if err != nil {
		return nil, false, err
	}
	s.PinTemp(StringValue(nameLS))

	nameKey, err := s.TryIntern("__name")
	if err != nil {
		return nil, false, err
	}
	s.PinTemp(StringValue(nameKey))
	mt.RawSetStr(s, nameKey, StringValue(nameLS))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, false, err
	}
	reg.RawSetStr(s, nameLS, TableValue(mt))
	if err := s.ConsumeMemErr(); err != nil {
		return nil, false, err
	}
	return mt, true, nil
}

// GetMetatableByName retrieves the named metatable registered in registry[name]
// (matching luaL_getmetatable).
func (s *State) GetMetatableByName(name string) *Table {
	v := s.registry().RawGetGoString(s, name)
	if !v.IsTable() {
		return nil
	}
	return s.asTable(v)
}

// SetMetatableByName assigns registry[tname] as v's metatable (matching luaL_setmetatable).
func (s *State) SetMetatableByName(v Value, tname string) error {
	s.setMetatableOf(v, s.GetMetatableByName(tname))
	return nil
}

// TestUserdataRaw checks whether v is a full userdata whose metatable equals registry[tname]
// (matching lauxlib.c:luaL_testudata).
func (s *State) TestUserdataRaw(v Value, tname string) (*Userdata, bool) {
	if !v.IsUserdata() {
		return nil, false
	}
	u := s.asUserdata(v)
	mt := s.UserdataMeta(u)
	if mt == nil {
		return nil, false
	}
	want := s.GetMetatableByName(tname)
	if want == nil || mt.self != want.self {
		return nil, false
	}
	return u, true
}

// CheckUserdataRaw validates 1-based argument narg as a full userdata with metatable tname
// (matching lauxlib.c:luaL_checkudata).
func (s *State) CheckUserdataRaw(args []Value, narg int, tname string) (*Userdata, error) {
	v := argAt(args, narg)
	if u, ok := s.TestUserdataRaw(v, tname); ok {
		return u, nil
	}
	return nil, s.TypeErrorVal(narg, v, tname)
}

// GetMetafield looks up raw field in v's metatable (matching lauxlib.c:luaL_getmetafield).
func (s *State) GetMetafield(v Value, field string) (Value, bool) {
	mt := s.getMetatableOf(v)
	if mt == nil {
		return NilValue(), false
	}
	fv := mt.RawGetGoString(s, field)
	if fv.IsNil() {
		return NilValue(), false
	}
	return fv, true
}

// CallMeta invokes metafield field(v) if present on v's metatable (matching lauxlib.c:luaL_callmeta).
func (s *State) CallMeta(v Value, field string) (Value, bool, error) {
	fn, ok := s.GetMetafield(v, field)
	if !ok {
		return NilValue(), false, nil
	}
	res, err := s.Call1(fn, v)
	if err != nil {
		return NilValue(), true, err
	}
	return res, true, nil
}

// ToStringMeta converts any Lua value to a Lua string Value, invoking __tostring when present
// (accepting string or number returns) and honoring __name on non-primitives
// (matching lauxlib.c:luaL_tolstring).
func (s *State) ToStringMeta(v Value) (Value, error) {
	if res, ok, err := s.CallMeta(v, "__tostring"); ok {
		if err != nil {
			return NilValue(), err
		}
		if res.IsString() {
			return res, nil
		}
		if res.IsNumber() {
			ls, ierr := s.TryIntern(s.FormatValue(res))
			if ierr != nil {
				return NilValue(), ierr
			}
			return StringValue(ls), nil
		}
		return NilValue(), s.auxError("'__tostring' must return a string")
	}
	switch {
	case v.IsString():
		return v, nil
	case v.IsNumber():
		ls, err := s.TryIntern(s.FormatValue(v))
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	case v.IsBool():
		if v.IsTrue() {
			return StringValue(s.intern.Intern("true")), nil
		}
		return StringValue(s.intern.Intern("false")), nil
	case v.IsNil():
		return StringValue(s.intern.Intern("nil")), nil
	default:
		kind := v.TypeName()
		if nm, ok := s.GetMetafield(v, "__name"); ok && nm.IsString() {
			kind = s.strOf(nm)
		}
		var addr string
		if v.isLightUD() {
			addr = v.formatLightUDAddr()
		} else {
			addr = fmt.Sprintf("0x%x", s.valueAddr(v))
		}
		joined, err := s.joinStringsWithCancel(kind, ": ", addr)
		if err != nil {
			return NilValue(), err
		}
		ls, err := s.TryIntern(joined)
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}
}

// Len returns the Lua length (#v) of v, invoking __len if present (matching lua_len).
func (s *State) Len(v Value) (Value, error) {
	if v.IsString() {
		return IntValue(int64(s.strLen(s.asString(v)))), nil
	}
	if v.IsTable() {
		t := s.asTable(v)
		if !t.hasMeta() {
			return IntValue(t.Len(s)), nil
		}
		if tm := s.getTM(t.Metatable(s), TMLen); !tm.IsNil() {
			return s.Call1(tm, v, v)
		}
		return IntValue(t.Len(s)), nil
	}
	if tm := s.getTMByObj(v, TMLen); !tm.IsNil() {
		return s.Call1(tm, v, v)
	}
	return NilValue(), s.runErrorf("attempt to get length of a %s value", s.vmObjTypeName(v))
}

// LenInt returns the Lua integer length of v (matching lauxlib.c:luaL_len).
func (s *State) LenInt(v Value) (int64, error) {
	lv, err := s.Len(v)
	if err != nil {
		return 0, err
	}
	n, ok, err := s.coerceInt(lv)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, s.auxError("object length is not an integer")
	}
	return n, nil
}

// GSub replaces all literal occurrences of pat in src with repl and returns a Lua string Value
// (matching lauxlib.c:luaL_gsub).
func (s *State) GSub(src, pat, repl string) (Value, error) {
	var b Buffer
	b.init(s)
	defer b.Close()
	if err := b.AddGSub(src, pat, repl); err != nil {
		return NilValue(), err
	}
	return b.Result()
}

// FormatErrno formats a POSIX errno matching C strerror() capitalization
// (e.g. syscall.ENOENT -> "No such file or directory").
func FormatErrno(errno syscall.Errno) string {
	if errno == 0 {
		return "(no extra info)"
	}
	msg := errno.Error()
	if len(msg) > 0 && msg[0] >= 'a' && msg[0] <= 'z' {
		b := []byte(msg)
		b[0] -= 'a' - 'A'
		return string(b)
	}
	return msg
}

// formatOSReason extracts the underlying POSIX error string (capitalized like C strerror)
// and numeric errno from err, stripping Go's *os.PathError / *os.LinkError op verb prefix.
func formatOSReason(err error) (reason string, code int64) {
	if err == nil {
		return "(no extra info)", 0
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return FormatErrno(errno), int64(errno)
	}
	code = 1
	var pe *os.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		return pe.Err.Error(), code
	case errors.As(err, &le):
		return le.Err.Error(), code
	default:
		return err.Error(), code
	}
}

// FileResult returns Lua 5.5.1 standard I/O results: [true] on success, or
// [nil, "fname: strerror", errno] / [nil, "strerror", errno] on failure
// (matching lauxlib.c:luaL_fileresult).
func (s *State) FileResult(ok bool, err error, fname string) ([]Value, error) {
	if ok && err == nil {
		return []Value{TrueValue()}, nil
	}
	reason, code := formatOSReason(err)
	msg := reason
	if fname != "" {
		msg = fmt.Sprintf("%s: %s", fname, reason)
	}
	ls, ierr := s.TryIntern(msg)
	if ierr != nil {
		return nil, ierr
	}
	return []Value{NilValue(), StringValue(ls), IntValue(code)}, nil
}

// fileResultNamed matches lauxlib.c:luaL_fileresult when a non-NULL filename pointer is passed,
// always prefixing "<fname>: " even when fname is "" (e.g. os.remove("") -> ": No such file or directory").
func (s *State) fileResultNamed(ok bool, err error, fname string) ([]Value, error) {
	if ok && err == nil {
		return []Value{TrueValue()}, nil
	}
	reason, code := formatOSReason(err)
	ls, ierr := s.TryIntern(fmt.Sprintf("%s: %s", fname, reason))
	if ierr != nil {
		return nil, ierr
	}
	return []Value{NilValue(), StringValue(ls), IntValue(code)}, nil
}

// ExecResult formats a child-process exit status matching lauxlib.c:luaL_execresult:
// [true, "exit", 0] on clean exit, [nil, "exit"|"signal", code] on non-zero exit/signal,
// or FileResult(false, err, "") when launching failed with an OS errno.
func (s *State) ExecResult(err error) ([]Value, error) {
	if err == nil {
		return []Value{TrueValue(), StringValue(s.intern.Intern("exit")), IntValue(0)}, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ProcessState != nil {
		kind, code := execExitInfo(ee)
		return []Value{NilValue(), StringValue(s.intern.Intern(kind)), IntValue(code)}, nil
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		return s.FileResult(false, err, "")
	}
	return []Value{NilValue(), StringValue(s.intern.Intern("exit")), IntValue(1)}, nil
}

// TableRef stores v in table t using Lua 5.5.1's t[1] freelist (matching lauxlib.c:luaL_ref).
// Returns RefNil (-1) if v is nil.
func (s *State) TableRef(t *Table, v Value) (int, error) {
	if v.IsNoneOrNil() {
		return RefNil, nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(TableValue(t))
	s.PinTemp(v)

	head := t.RawGetInt(s, 1)
	var ref int
	if head.IsNumber() {
		if iv, ok := head.toInt(); ok {
			ref = int(iv)
		}
	} else {
		ref = 0
		t.RawSetInt(s, 1, IntValue(0))
		if err := s.ConsumeMemErr(); err != nil {
			return NoRef, err
		}
	}
	if ref != 0 {
		next := t.RawGetInt(s, int64(ref))
		t.RawSetInt(s, 1, next)
		if err := s.ConsumeMemErr(); err != nil {
			return NoRef, err
		}
	} else {
		ref = int(t.Len(s)) + 1
	}
	t.RawSetInt(s, int64(ref), v)
	if err := s.ConsumeMemErr(); err != nil {
		return NoRef, err
	}
	return ref, nil
}

// TableUnref releases ref from table t back onto Lua 5.5.1's t[1] freelist
// (matching lauxlib.c:luaL_unref). Negative refs (RefNil, NoRef) are no-ops.
func (s *State) TableUnref(t *Table, ref int) {
	if ref < 0 {
		return
	}
	head := t.RawGetInt(s, 1)
	t.RawSetInt(s, int64(ref), head)
	t.RawSetInt(s, 1, IntValue(int64(ref)))
}

// GetSubTable ensures t[fname] is a table, creating and assigning an empty table if absent.
// Returns (subtable, existed, err) matching lauxlib.c:luaL_getsubtable.
func (s *State) GetSubTable(t *Table, fname string) (*Table, bool, error) {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(TableValue(t))

	v, err := s.Field(TableValue(t), fname)
	if err != nil {
		return nil, false, err
	}
	if v.IsTable() {
		return s.asTable(v), true, nil
	}
	sub, err := s.TryNewTable(0, 0)
	if err != nil {
		return nil, false, err
	}
	s.PinTemp(TableValue(sub))
	if err := s.SetField(TableValue(t), fname, TableValue(sub)); err != nil {
		return nil, false, err
	}
	return sub, false, nil
}

// SetFuncs registers all entries into table t, binding upvals (up to 255) to each function
// (matching lauxlib.c:luaL_setfuncs).
func (s *State) SetFuncs(t *Table, entries []FuncEntry, upvals ...Value) error {
	if len(upvals) > 255 {
		return s.auxError("too many upvalues")
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(TableValue(t))
	for _, uv := range upvals {
		s.PinTemp(uv)
	}
	for _, e := range entries {
		var val Value
		if e.Func == nil && e.Func1 == nil {
			val = FalseValue()
		} else {
			nf := &NativeFunc{
				Name:        e.Name,
				Fn:          e.Func,
				FastFn:      e.Func1,
				NumUpvals:   uint8(len(upvals)),
				Collectable: len(upvals) > 0,
				upvals:      upvals,
			}
			var err error
			val, err = s.TryAllocNative(nf)
			nf.upvals = nil
			if err != nil {
				return err
			}
		}
		if err := s.SetField(TableValue(t), e.Name, val); err != nil {
			return err
		}
	}
	return nil
}

// NewLib creates a new table sized for entries and populates it via SetFuncs
// (matching lauxlib.h:luaL_newlib).
func (s *State) NewLib(entries []FuncEntry, upvals ...Value) (*Table, error) {
	if len(upvals) > 255 {
		return nil, s.auxError("too many upvalues")
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	for _, uv := range upvals {
		s.PinTemp(uv)
	}
	t, err := s.TryNewTable(0, len(entries))
	if err != nil {
		return nil, err
	}
	if err := s.SetFuncs(t, entries, upvals...); err != nil {
		return nil, err
	}
	return t, nil
}

// Preload registers loader in registry._PRELOAD[modname] for lazy require().
func (s *State) Preload(modname string, loader *NativeFunc) error {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if loader != nil {
		for _, uv := range loader.upvals {
			s.PinTemp(uv)
		}
	}
	preload, _, err := s.GetSubTable(s.registry(), "_PRELOAD")
	if err != nil {
		return err
	}
	s.PinTemp(TableValue(preload))

	fnVal, err := s.TryAllocNative(loader)
	if err != nil {
		return err
	}
	return s.SetField(TableValue(preload), modname, fnVal)
}

// OpenSelectedLibs opens all libraries in load immediately and registers lazy loaders for
// preload &^ load into registry._PRELOAD (matching Lua 5.5 linit.c:luaL_openselectedlibs).
func (s *State) OpenSelectedLibs(load, preload LibMask) error {
	if load != LibNone {
		s.OpenLibs(load)
		if err := s.ConsumeMemErr(); err != nil {
			return err
		}
	}
	if rem := preload &^ load; rem != LibNone {
		s.PreloadLibs(rem)
		if err := s.ConsumeMemErr(); err != nil {
			return err
		}
	}
	return nil
}

// PushFString formats a Lua string supporting the exact Lua 5.5 luaO_pushvfstring specifiers:
// %%, %s, %c, %d, %I, %f, %p, %U (copying unknown %X verbatim).
func (s *State) PushFString(format string, args ...any) (Value, error) {
	var b Buffer
	b.init(s)
	defer b.Close()

	argIdx := 0
	nextArg := func() any {
		if argIdx >= len(args) {
			return nil
		}
		a := args[argIdx]
		argIdx++
		return a
	}

	i := 0
	for i < len(format) {
		pct := strings.IndexByte(format[i:], '%')
		if pct < 0 {
			if _, err := b.WriteString(format[i:]); err != nil {
				return NilValue(), err
			}
			break
		}
		if pct > 0 {
			if _, err := b.WriteString(format[i : i+pct]); err != nil {
				return NilValue(), err
			}
		}
		i += pct
		if i+1 >= len(format) {
			if err := b.WriteByte('%'); err != nil {
				return NilValue(), err
			}
			break
		}
		spec := format[i+1]
		i += 2
		switch spec {
		case '%':
			if err := b.WriteByte('%'); err != nil {
				return NilValue(), err
			}
		case 's':
			a := nextArg()
			var str string
			switch v := a.(type) {
			case nil:
				str = "(null)"
			case string:
				str = CutAtNUL(v)
			case []byte:
				str = CutAtNUL(string(v))
			case Value:
				if v.IsNil() {
					str = "(null)"
				} else {
					str = CutAtNUL(s.FormatValue(v))
				}
			default:
				str = fmt.Sprint(v)
			}
			if _, err := b.WriteString(str); err != nil {
				return NilValue(), err
			}
		case 'c':
			c := byte(toInt64Arg(nextArg()))
			if err := b.WriteByte(c); err != nil {
				return NilValue(), err
			}
		case 'd':
			n := int64(int32(toInt64Arg(nextArg())))
			if _, err := b.WriteString(strconv.FormatInt(n, 10)); err != nil {
				return NilValue(), err
			}
		case 'I':
			n := toInt64Arg(nextArg())
			if _, err := b.WriteString(strconv.FormatInt(n, 10)); err != nil {
				return NilValue(), err
			}
		case 'f':
			f := toFloat64Arg(nextArg())
			if _, err := b.WriteString(FormatFloat(f)); err != nil {
				return NilValue(), err
			}
		case 'p':
			ptr := toUintptrArg(s, nextArg())
			if _, err := b.WriteString(fmt.Sprintf("0x%x", ptr)); err != nil {
				return NilValue(), err
			}
		case 'U':
			u := uint32(toUint64Arg(nextArg()))
			var tmp [8]byte
			enc := luastdlib.AppendUTF8Esc(tmp[:0], u)
			if _, err := b.Write(enc); err != nil {
				return NilValue(), err
			}
		default:
			if _, err := b.WriteString(format[i-2 : i]); err != nil {
				return NilValue(), err
			}
		}
	}
	return b.Result()
}

func toInt64Arg(a any) int64 {
	switch v := a.(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case int32:
		return int64(v)
	case int16:
		return int64(v)
	case int8:
		return int64(v)
	case uint:
		return int64(v)
	case uint64:
		return int64(v)
	case uint32:
		return int64(v)
	case uint16:
		return int64(v)
	case uint8:
		return int64(v)
	case float64:
		return int64(v)
	case float32:
		return int64(v)
	case Value:
		if n, ok := v.toInt(); ok {
			return n
		}
		return 0
	default:
		return 0
	}
}

func toUint64Arg(a any) uint64 {
	switch v := a.(type) {
	case uint64:
		return v
	case uint:
		return uint64(v)
	case uint32:
		return uint64(v)
	case int:
		return uint64(v)
	case int64:
		return uint64(v)
	case int32:
		return uint64(v)
	default:
		return uint64(toInt64Arg(a))
	}
}

func toFloat64Arg(a any) float64 {
	switch v := a.(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case int32:
		return float64(v)
	case uint:
		return float64(v)
	case uint64:
		return float64(v)
	case Value:
		if f, ok := v.toFloat(); ok {
			return f
		}
		return 0
	default:
		return 0
	}
}

func toUintptrArg(s *State, a any) uintptr {
	switch v := a.(type) {
	case uintptr:
		return v
	case unsafe.Pointer:
		return uintptr(v)
	case Value:
		return s.valueAddr(v)
	case int:
		return uintptr(v)
	case int64:
		return uintptr(v)
	case uint64:
		return uintptr(v)
	default:
		return 0
	}
}

// FormatNumber formats a numeric Value to its Lua 5.5 string representation
// (matching lua_numbertocstring). Returns ("", false) for non-numbers.
func (s *State) FormatNumber(v Value) (string, bool) {
	if v.isInt() {
		return strconv.FormatInt(v.intVal(), 10), true
	}
	if v.IsFloat() {
		return FormatFloat(v.floatVal()), true
	}
	return "", false
}

// StringToNumber parses str as a Lua 5.5 numeral (matching lua_stringtonumber / luaO_str2num).
// Returns (value, len(str)+1) on success, or (NilValue(), 0) on failure.
func (s *State) StringToNumber(str string) (Value, int) {
	cstr := CutAtNUL(str)
	if i, f, isInt, ok := luastdlib.StrToNum(cstr); ok {
		if isInt {
			return IntValue(i), len(cstr) + 1
		}
		return FloatValue(f), len(cstr) + 1
	}
	return NilValue(), 0
}

// Arith performs one of the 14 Lua 5.5.1 arithmetic/bitwise operations (matching lua_arith).
// For unary OpUnm and OpBNot, b is ignored and a is passed as both metamethod operands.
func (s *State) Arith(op ArithOp, a, b Value) (Value, error) {
	switch op {
	case OpAdd:
		if BothInt(a, b) {
			return IntValue(a.intVal() + b.intVal()), nil
		}
		if fa, oka := a.toFloat(); oka {
			if fb, okb := b.toFloat(); okb {
				return FloatValue(fa + fb), nil
			}
		}
		return s.tryArithTM(a, b, TMAdd)
	case OpSub:
		if BothInt(a, b) {
			return IntValue(a.intVal() - b.intVal()), nil
		}
		if fa, oka := a.toFloat(); oka {
			if fb, okb := b.toFloat(); okb {
				return FloatValue(fa - fb), nil
			}
		}
		return s.tryArithTM(a, b, TMSub)
	case OpMul:
		if BothInt(a, b) {
			return IntValue(a.intVal() * b.intVal()), nil
		}
		if fa, oka := a.toFloat(); oka {
			if fb, okb := b.toFloat(); okb {
				return FloatValue(fa * fb), nil
			}
		}
		return s.tryArithTM(a, b, TMMul)
	case OpDiv:
		if fa, oka := a.toFloat(); oka {
			if fb, okb := b.toFloat(); okb {
				return FloatValue(fa / fb), nil
			}
		}
		return s.tryArithTM(a, b, TMDiv)
	case OpPow:
		if fa, oka := a.toFloat(); oka {
			if fb, okb := b.toFloat(); okb {
				return FloatValue(math.Pow(fa, fb)), nil
			}
		}
		return s.tryArithTM(a, b, TMPow)
	case OpIDiv:
		if BothInt(a, b) {
			q, err := IntDiv(a.intVal(), b.intVal())
			if err != nil {
				return NilValue(), s.runError(err.Error())
			}
			return IntValue(q), nil
		}
		if fa, oka := a.toFloat(); oka {
			if fb, okb := b.toFloat(); okb {
				return FloatValue(math.Floor(fa / fb)), nil
			}
		}
		return s.tryArithTM(a, b, TMIDiv)
	case OpMod:
		if BothInt(a, b) {
			r, err := IntMod(a.intVal(), b.intVal())
			if err != nil {
				return NilValue(), s.runError(err.Error())
			}
			return IntValue(r), nil
		}
		if fa, oka := a.toFloat(); oka {
			if fb, okb := b.toFloat(); okb {
				return FloatValue(FloatMod(fa, fb)), nil
			}
		}
		return s.tryArithTM(a, b, TMMod)
	case OpUnm:
		if a.isInt() {
			return IntValue(-a.intVal()), nil
		}
		if a.IsFloat() {
			return FloatValue(-a.floatVal()), nil
		}
		return s.tryArithTM(a, a, TMUnm)
	case OpBAnd:
		if ia, oka := a.toInt(); oka {
			if ib, okb := b.toInt(); okb {
				return IntValue(ia & ib), nil
			}
		}
		return s.tryArithTM(a, b, TMBand)
	case OpBOr:
		if ia, oka := a.toInt(); oka {
			if ib, okb := b.toInt(); okb {
				return IntValue(ia | ib), nil
			}
		}
		return s.tryArithTM(a, b, TMBor)
	case OpBXor:
		if ia, oka := a.toInt(); oka {
			if ib, okb := b.toInt(); okb {
				return IntValue(ia ^ ib), nil
			}
		}
		return s.tryArithTM(a, b, TMBxor)
	case OpShl:
		if ia, oka := a.toInt(); oka {
			if ib, okb := b.toInt(); okb {
				return IntValue(ShiftLeft(ia, ib)), nil
			}
		}
		return s.tryArithTM(a, b, TMShl)
	case OpShr:
		if ia, oka := a.toInt(); oka {
			if ib, okb := b.toInt(); okb {
				return IntValue(ShiftRight(ia, ib)), nil
			}
		}
		return s.tryArithTM(a, b, TMShr)
	case OpBNot:
		if ia, oka := a.toInt(); oka {
			return IntValue(^ia), nil
		}
		return s.tryArithTM(a, a, TMBnot)
	default:
		return NilValue(), s.runError("invalid arithmetic operator")
	}
}

func (s *State) tryArithTM(a, b Value, tm TM) (Value, error) {
	mm := s.getTMByObj(a, tm)
	if mm.IsNil() {
		mm = s.getTMByObj(b, tm)
	}
	if !mm.IsNil() {
		return s.Call1(mm, a, b)
	}
	return NilValue(), s.mmBinError(nil, 0, tm, a, b, -1, -1)
}

func (s *State) lessEqual(a, b Value) (bool, error) {
	if a.IsString() && b.IsString() {
		cmp, err := s.compareStrings(s.asString(a), s.asString(b))
		if err != nil {
			return false, err
		}
		return cmp <= 0, nil
	}
	if BothInt(a, b) {
		return a.intVal() <= b.intVal(), nil
	}
	if BothFloat(a, b) {
		return a.floatVal() <= b.floatVal(), nil
	}
	if a.isInt() && b.IsFloat() {
		return LEIntFloat(a.intVal(), b.floatVal()), nil
	}
	if a.IsFloat() && b.isInt() {
		return LEFloatInt(a.floatVal(), b.intVal()), nil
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
		return !res.isFalsy(), nil
	}
	return false, s.compareError(a, b)
}

// Compare performs one of the 3 Lua 5.5.1 comparisons (CompareEQ, CompareLT, CompareLE)
// honoring metamethods (matching lapi.c:lua_compare). Invalid (None) operands return false.
func (s *State) Compare(op CompareOp, a, b Value) (bool, error) {
	if a.IsNone() || b.IsNone() {
		return false, nil
	}
	switch op {
	case CompareEQ:
		return s.equalValues(a, b)
	case CompareLT:
		return s.lessThan(a, b)
	case CompareLE:
		return s.lessEqual(a, b)
	default:
		return false, nil
	}
}

// Concat concatenates vals right-to-left honoring __concat metamethods (matching lua_concat).
// Returns "" for 0 values and vals[0] unchanged for 1 value.
func (s *State) Concat(vals ...Value) (Value, error) {
	if len(vals) == 0 {
		return StringValue(s.intern.Intern("")), nil
	}
	if len(vals) == 1 {
		return vals[0], nil
	}
	var workBuf [8]Value
	var marksBuf [8]int
	var work []Value
	var pinMarks []int
	if len(vals) <= len(workBuf) {
		work = workBuf[:len(vals)]
		pinMarks = marksBuf[:len(vals)]
	} else {
		work = make([]Value, len(vals))
		pinMarks = make([]int, len(vals))
	}
	copy(work, vals)

	// Root all pending operands in LIFO order matching right-to-left reduction so GC
	// triggered by __concat metamethods or Buffer allocations cannot collect pending
	// operands, while consumed operands are unrooted immediately as top decreases.
	baseMark := s.PinTempMark()
	defer s.UnpinTemp(baseMark)
	for i := range work {
		pinMarks[i] = s.PinTempMark()
		s.PinTemp(work[i])
	}

	top := len(work)
	for top > 1 {
		a, b := work[top-2], work[top-1]
		if (!a.IsString() && !a.IsNumber()) || (!b.IsString() && !b.IsNumber()) {
			mm := s.getTMByObj(a, TMConcat)
			if mm.IsNil() {
				mm = s.getTMByObj(b, TMConcat)
			}
			if mm.IsNil() {
				bad := a
				if a.IsString() || a.IsNumber() {
					bad = b
				}
				return NilValue(), s.runErrorf("attempt to concatenate a %s value", s.vmObjTypeName(bad))
			}
			res, err := s.Call1(mm, a, b)
			if err != nil {
				return NilValue(), err
			}
			s.UnpinTemp(pinMarks[top-2])
			work[top-2] = res
			top--
			if top > 1 {
				s.PinTemp(res)
			}
			continue
		}
		// Coalesce contiguous string/number run from right to left.
		start := top - 2
		for start > 0 && (work[start-1].IsString() || work[start-1].IsNumber()) {
			start--
		}
		var buf Buffer
		buf.init(s)
		for i := start; i < top; i++ {
			if err := buf.AddValue(work[i]); err != nil {
				buf.Close()
				return NilValue(), err
			}
		}
		joined, err := buf.Result()
		if err != nil {
			return NilValue(), err
		}
		s.UnpinTemp(pinMarks[start])
		work[start] = joined
		top = start + 1
		if top > 1 {
			s.PinTemp(joined)
		}
	}
	return work[0], nil
}

// Index reads target[key] honoring __index metamethods (matching lua_gettable).
func (s *State) Index(target, key Value) (Value, error) {
	if target.IsTable() {
		t := s.asTable(target)
		if err := s.ensureLookupKeyHash(t, key); err != nil {
			return NilValue(), err
		}
		v := t.RawGet(s, key)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	return s.finishGet(target, key)
}

// finishSet completes target[key] = val across __newindex metamethod chains
// (matching PUC-Rio lvm.c:luaV_finishset).
func (s *State) finishSet(target, key, val Value) error {
	cur := target
	for range maxTagLoop {
		var tm Value
		if cur.IsTable() {
			t := s.asTable(cur)
			tm = s.getTM(t.Metatable(s), TMNewIndex)
			if tm.IsNil() {
				return t.RawSet(s, key, val)
			}
		} else {
			tm = s.getTMByObj(cur, TMNewIndex)
			if tm.IsNil() {
				return s.runErrorf("attempt to index a %s value", s.vmObjTypeName(cur))
			}
		}
		if tm.IsFunction() {
			_, err := s.Call(tm, cur, key, val)
			return err
		}
		cur = tm
		if cur.IsTable() {
			t := s.asTable(cur)
			if err := s.ensureLookupKeyHash(t, key); err != nil {
				return err
			}
			if !t.RawGet(s, key).IsNil() {
				return t.RawSet(s, key, val)
			}
		}
	}
	return s.runError("'__newindex' chain too long; possible loop")
}

// SetIndex assigns target[key] = val honoring __newindex metamethods (matching lua_settable).
func (s *State) SetIndex(target, key, val Value) error {
	if val.IsNone() {
		val = NilValue()
	}
	if target.IsTable() {
		t := s.asTable(target)
		if err := s.ensureLookupKeyHash(t, key); err != nil {
			return err
		}
		if !t.RawGet(s, key).IsNil() || t.metaRef == arena.NullRef || s.getTM(t.Metatable(s), TMNewIndex).IsNil() {
			return t.RawSet(s, key, val)
		}
	}
	return s.finishSet(target, key, val)
}

// Field reads target[key] honoring __index metamethods (matching lua_getfield).
func (s *State) Field(target Value, key string) (Value, error) {
	if target.IsTable() {
		t := s.asTable(target)
		v := t.RawGetGoString(s, key)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(target)
	ls, err := s.TryIntern(key)
	if err != nil {
		return NilValue(), err
	}
	s.PinTemp(StringValue(ls))
	return s.finishGet(target, StringValue(ls))
}

// SetField assigns target[key] = val honoring __newindex metamethods (matching lua_setfield).
func (s *State) SetField(target Value, key string, val Value) error {
	if val.IsNone() {
		val = NilValue()
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	s.PinTemp(target)
	s.PinTemp(val)
	ls, err := s.TryIntern(key)
	if err != nil {
		return err
	}
	s.PinTemp(StringValue(ls))
	return s.tableSetStr(target, ls, val)
}

// IndexInt reads target[idx] honoring __index metamethods (matching lua_geti).
func (s *State) IndexInt(target Value, idx int64) (Value, error) {
	return s.tableGetInt(target, idx)
}

// SetIndexInt assigns target[idx] = val honoring __newindex metamethods (matching lua_seti).
func (s *State) SetIndexInt(target Value, idx int64, val Value) error {
	if val.IsNone() {
		val = NilValue()
	}
	return s.tableSetInt(target, idx, val)
}

// RawGetPtr reads t[lightuserdata(p)] without invoking metamethods (matching lua_rawgetp).
func (t *Table) RawGetPtr(s *State, p unsafe.Pointer) Value {
	return t.RawGet(s, LightUDValue(p))
}

// RawSetPtr sets t[lightuserdata(p)] = val without invoking metamethods (matching lua_rawsetp).
func (t *Table) RawSetPtr(s *State, p unsafe.Pointer, val Value) error {
	return t.RawSet(s, LightUDValue(p), val)
}

// RawGetPtrID reads t[lightuserdata(id)] without invoking metamethods (matching lua_rawgetp).
func (t *Table) RawGetPtrID(s *State, id uintptr) Value {
	return t.RawGet(s, LightUDAddrValue(id))
}

// RawSetPtrID sets t[lightuserdata(id)] = val without invoking metamethods (matching lua_rawsetp).
func (t *Table) RawSetPtrID(s *State, id uintptr, val Value) error {
	return t.RawSet(s, LightUDAddrValue(id), val)
}

// ClosureUpvalue reads the 1-based upvalue of the currently executing native C closure
// (matching lua_upvalueindex(idx)), returning NoneValue() if out of range or not in a native closure.
func (s *State) ClosureUpvalue(idx int) Value {
	if idx < 1 {
		return NoneValue()
	}
	th := s.cur()
	if th == nil || th.nframe == 0 {
		return NoneValue()
	}
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	if cf.kind != frameNative {
		return NoneValue()
	}
	v, ok := s.nativeUpvalGet(cf.nativeFn, idx-1)
	if !ok {
		return NoneValue()
	}
	return v
}

// SetClosureUpvalue updates the 1-based upvalue of the currently executing native C closure
// with GC write barrier, returning false if out of range or not in a native closure.
func (s *State) SetClosureUpvalue(idx int, val Value) bool {
	if idx < 1 {
		return false
	}
	th := s.cur()
	if th == nil || th.nframe == 0 {
		return false
	}
	cf := &th.framesSlice(s.arena)[th.nframe-1]
	if cf.kind != frameNative {
		return false
	}
	if val.IsNone() {
		val = NilValue()
	}
	return s.nativeUpvalSet(cf.nativeFn, idx-1, val)
}

type loadReaderReadErr struct {
	err error
}

func (e loadReaderReadErr) Error() string { return e.err.Error() }
func (e loadReaderReadErr) Unwrap() error { return e.err }

type loadErrReader struct {
	r io.Reader
}

func (lr loadErrReader) Read(p []byte) (int, error) {
	n, err := lr.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, loadReaderReadErr{err: err}
	}
	return n, err
}

func (s *State) newLoadLuaError(msg string, kind ErrorKind) *LuaError {
	return &LuaError{
		Val:    s.internErrStr(msg),
		Kind:   kind,
		msg:    msg,
		hasMsg: true,
	}
}

// wrapLoadErr normalizes errors returned by LoadBytes/LoadString/LoadReader/LoadFile to
// PUC-Rio Lua 5.5.1 status codes: preserving uncatchable cancellation errors and existing
// *LuaError values (ErrMem, parser "C stack overflow" ErrRun, reader *LuaError), marking
// underlying non-*LuaError reader failures and block-too-big errors as ErrRun, and marking
// all mode, syntax, undump, and bytecode verification errors as ErrSyntax.
func (s *State) wrapLoadErr(err error) error {
	if err == nil {
		return nil
	}
	if isUncatchableErr(err) || errors.Is(err, errCoroCloseSelf) {
		return err
	}
	var le *LuaError
	if errors.As(err, &le) {
		return s.materializeLuaError(le)
	}
	var rre loadReaderReadErr
	if errors.As(err, &rre) {
		le := s.newLoadLuaError(rre.err.Error(), ErrRun)
		le.Cause = rre.err
		return le
	}
	if errors.Is(err, errBlockTooBig) {
		return s.newLoadLuaError(err.Error(), ErrRun)
	}
	return s.newLoadLuaError(err.Error(), ErrSyntax)
}

func resolveLoadMode(mode LoadMode) string {
	if mode == "" {
		return string(LoadModeAny)
	}
	return string(mode)
}

// LoadBytes compiles or undumps a Lua 5.5.1 chunk from data without BOM/shebang stripping
// (matching luaL_loadbufferx).
func (s *State) LoadBytes(chunkName string, data []byte, mode LoadMode) (Value, error) {
	if chunkName == "" {
		chunkName = string(data)
	}
	fn, err := s.loadChunkBytes(data, chunkName, resolveLoadMode(mode), NilValue(), false)
	if err != nil {
		return NilValue(), s.wrapLoadErr(err)
	}
	return fn, nil
}

// LoadString compiles or undumps a Lua 5.5.1 chunk from src without BOM/shebang stripping
// (matching luaL_loadbufferx).
func (s *State) LoadString(chunkName, src string, mode LoadMode) (Value, error) {
	if chunkName == "" {
		chunkName = src
	}
	fn, err := s.loadChunkString(src, chunkName, resolveLoadMode(mode), NilValue(), false, false)
	if err != nil {
		return NilValue(), s.wrapLoadErr(err)
	}
	return fn, nil
}

// LoadReader streams a text or binary Lua 5.5.1 chunk from r without BOM/shebang stripping
// (matching lua_load).
func (s *State) LoadReader(chunkName string, r io.Reader, mode LoadMode) (Value, error) {
	if r == nil {
		return NilValue(), s.newLoadLuaError("cannot read "+chunkName+": nil reader", ErrRun)
	}
	fn, err := s.loadChunkReader(loadErrReader{r: r}, chunkName, resolveLoadMode(mode), NilValue(), false, false)
	if err != nil {
		return NilValue(), s.wrapLoadErr(err)
	}
	return fn, nil
}

// LoadFile opens and loads a Lua 5.5.1 file (or stdin when path == ""), stripping UTF-8 BOM
// and an optional leading '#' comment line (matching lauxlib.c:luaL_loadfilex).
func (s *State) LoadFile(path string, mode LoadMode) (Value, error) {
	m := resolveLoadMode(mode)
	var chunkName string
	var r io.Reader
	if path == "" {
		chunkName = "=stdin"
		r = s.StdinReader()
	} else {
		chunkName = "@" + path
		f, err := os.Open(path)
		if err != nil {
			reason, _ := formatOSReason(err)
			return NilValue(), s.newLoadLuaError("cannot open "+path+": "+reason, ErrFile)
		}
		defer f.Close()
		r = f
	}
	fn, err := s.loadChunkReader(r, chunkName, m, NilValue(), false, true)
	if err != nil {
		if isUncatchableErr(err) || errors.Is(err, errCoroCloseSelf) {
			return NilValue(), err
		}
		var fre loadFileReadErr
		if errors.As(err, &fre) {
			target := "stdin"
			if path != "" {
				target = path
			}
			// lauxlib.c:853 clears errno before fclose; read failure reports "cannot read <name>".
			return NilValue(), s.newLoadLuaError("cannot read "+target, ErrFile)
		}
		return NilValue(), s.wrapLoadErr(err)
	}
	return fn, nil
}

// Dump serializes a Lua closure to Lua 5.5.1 binary bytecode (matching lua_dump).
func (s *State) Dump(fn Value, strip bool) ([]byte, error) {
	if !fn.isClosure() {
		return nil, s.auxError("unable to dump given function")
	}
	var buf bytes.Buffer
	if err := s.DumpTo(fn, &buf, strip); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DumpTo writes Lua 5.5.1 binary bytecode of a Lua closure to w (matching lua_dump).
func (s *State) DumpTo(fn Value, w io.Writer, strip bool) error {
	if !fn.isClosure() {
		return s.auxError("unable to dump given function")
	}
	bp := s.boundProtoOf(s.asClosure(fn))
	return bytecode.DumpTo(w, bp.proto, strip)
}
