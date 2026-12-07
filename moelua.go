package moelua

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/vm"
)

// Lua 5.5.1 version constants matching PUC-Rio lua.h.
const (
	VersionMajor      = "5"
	VersionMinor      = "5"
	VersionRelease    = "1"
	VersionNum        = 505
	VersionReleaseNum = 50501
	Version           = "Lua 5.5"
	Release           = "Lua 5.5.1"
)

// LoadMode restricts chunk formats accepted by LoadString, LoadBytes, LoadReader, and LoadFile.
type LoadMode string

const (
	LoadModeAny    LoadMode = "bt"
	LoadModeBinary LoadMode = "b"
	LoadModeText   LoadMode = "t"
)

func resolveLoadMode(mode []LoadMode) string {
	if len(mode) > 0 && mode[0] != "" {
		return string(mode[0])
	}
	return string(LoadModeAny)
}

// LibMask selects which Lua 5.5.1 standard libraries are opened in a State or Template,
// mirroring PUC-Rio Lua 5.5's luaL_openselectedlibs bitmask plus a sandboxed package option.
type LibMask = vm.LibMask

const (
	LibNone        = vm.LibNone
	LibBase        = vm.LibBase
	LibBaseFile    = vm.LibBaseFile
	LibPackage     = vm.LibPackage
	LibPackageSafe = vm.LibPackageSafe
	LibCoroutine   = vm.LibCoroutine
	LibString      = vm.LibString
	LibUTF8        = vm.LibUTF8
	LibTable       = vm.LibTable
	LibMath        = vm.LibMath
	LibIO          = vm.LibIO
	LibOS          = vm.LibOS
	LibDebug       = vm.LibDebug
	LibAll         = vm.LibAll
	LibSafe        = vm.LibSafe
)

// ArithOp identifies a Lua 5.5 arithmetic or bitwise operation (matching lua.h LUA_OP*).
type ArithOp = vm.ArithOp

const (
	OpAdd  ArithOp = vm.OpAdd
	OpSub  ArithOp = vm.OpSub
	OpMul  ArithOp = vm.OpMul
	OpMod  ArithOp = vm.OpMod
	OpPow  ArithOp = vm.OpPow
	OpDiv  ArithOp = vm.OpDiv
	OpIDiv ArithOp = vm.OpIDiv
	OpBAnd ArithOp = vm.OpBAnd
	OpBOr  ArithOp = vm.OpBOr
	OpBXor ArithOp = vm.OpBXor
	OpShl  ArithOp = vm.OpShl
	OpShr  ArithOp = vm.OpShr
	OpUnm  ArithOp = vm.OpUnm
	OpBNot ArithOp = vm.OpBNot
)

// CompareOp identifies a Lua 5.5 comparison operation (matching lua.h LUA_OP*).
type CompareOp = vm.CompareOp

const (
	CmpEQ CompareOp = vm.CmpEQ
	CmpLT CompareOp = vm.CmpLT
	CmpLE CompareOp = vm.CmpLE
)

// GoFunc is a Go function callable from Lua.
type GoFunc func(s *State, args []Value) ([]Value, error)

// GoFunc1 is a zero-allocation single-return Go function callable from Lua.
type GoFunc1 func(s *State, args []Value) (Value, error)

// ContFunc is invoked when a coroutine resumes after yielding inside YieldCont,
// CallCont, or PCallCont (matching PUC-Rio lua_KFunction; Go closures capture state directly).
type ContFunc func(s *State, status ErrorKind, args []Value) ([]Value, error)

// AllocHook intercepts managed VM allocations and returns false to reject them with ErrMem
// (matching lua_Alloc / lua_setallocf).
type AllocHook = vm.AllocHook

// WarnFunc receives Lua warning messages emitted via warn() or State.Warning
// (matching lua_WarnFunction).
type WarnFunc = vm.WarnHook

// PanicFunc is invoked when an unprotected runtime error occurs (matching lua_atpanic).
type PanicFunc func(s *State, err error)

// State is a single-goroutine Lua 5.5.1 execution environment.
// Call Close when finished to flush open files and run remaining __gc finalizers in LIFO order.
type State struct {
	vm     vm.State // MUST remain at offset 0 for zero-cost fromVM()
	closed bool
}

const _ = uint(unsafe.Offsetof(State{}.vm))

func fromVM(raw *vm.State) *State {
	return (*State)(unsafe.Pointer(raw))
}

type preloadSpec struct {
	name   string
	loader GoFunc
}

// Option configures a newly created State or Template.
type Option func(*stateConfig)

type stateConfig struct {
	out         io.Writer
	outSet      bool
	errOut      io.Writer
	errOutSet   bool
	memLimit    int64
	allocHook   AllocHook
	warnFn      WarnFunc
	hasSeed     bool
	seed        uint32
	hasExtra    bool
	extra       any
	ctx         context.Context
	insnLimit   int64
	fsList      []fs.FS
	preloads    []preloadSpec
	hasLibs     bool
	libs        LibMask
	preloadLibs LibMask
	noEnv       bool
	jit         bool
}

// WithOutput redirects Lua print() output to w (passing nil silences output).
func WithOutput(w io.Writer) Option {
	return func(c *stateConfig) { c.out = w; c.outSet = true }
}

// WithErrorOutput redirects Lua warn() output to w (passing nil silences default stderr warnings).
func WithErrorOutput(w io.Writer) Option {
	return func(c *stateConfig) { c.errOut = w; c.errOutSet = true }
}

// WithMemoryLimit sets a per-State VM-accounted memory cap in bytes (<= 0 disables).
func WithMemoryLimit(bytes int64) Option {
	return func(c *stateConfig) { c.memLimit = bytes }
}

// WithAllocHook installs a custom allocation hook (matching lua_setallocf).
func WithAllocHook(fn AllocHook) Option {
	return func(c *stateConfig) { c.allocHook = fn }
}

// WithWarnFunc installs a custom Lua warning handler (matching lua_setwarnf).
func WithWarnFunc(fn WarnFunc) Option {
	return func(c *stateConfig) { c.warnFn = fn }
}

// WithSeed configures the per-State string hash seed (matching lua_newstate seed).
func WithSeed(seed uint32) Option {
	return func(c *stateConfig) { c.hasSeed = true; c.seed = seed }
}

// WithExtra attaches an arbitrary host-defined per-State extension value
// (matching lua_getextraspace).
func WithExtra(v any) Option {
	return func(c *stateConfig) { c.hasExtra = true; c.extra = v }
}

// WithContext attaches a context.Context for cooperative cancellation and deadlines.
func WithContext(ctx context.Context) Option {
	return func(c *stateConfig) { c.ctx = ctx }
}

// WithInstructionLimit sets a deterministic VM instruction step budget (<= 0 disables).
func WithInstructionLimit(limit int64) Option {
	return func(c *stateConfig) { c.insnLimit = limit }
}

// WithFS registers an io/fs.FS module searcher into package.searchers.
func WithFS(fsys fs.FS) Option {
	return func(c *stateConfig) {
		if fsys != nil {
			c.fsList = append(c.fsList, fsys)
		}
	}
}

// WithNoEnv ignores LUA_PATH/LUA_CPATH environment variables (equivalent to lua -E).
func WithNoEnv() Option {
	return func(c *stateConfig) { c.noEnv = true }
}

// WithLibs selects which Lua 5.5.1 standard libraries are opened (default LibAll).
func WithLibs(mask LibMask) Option {
	return func(c *stateConfig) { c.hasLibs = true; c.libs = mask }
}

// WithPreloadLibs registers lazy loaders for the selected standard libraries into package.preload.
func WithPreloadLibs(mask LibMask) Option {
	return func(c *stateConfig) { c.preloadLibs |= mask }
}

// WithPreload registers a Go module loader into package.preload[name].
func WithPreload(name string, loader GoFunc) Option {
	return func(c *stateConfig) {
		c.preloads = append(c.preloads, preloadSpec{name: name, loader: loader})
	}
}

// WithJIT opts this State into the optional native JIT execution tier on supported platforms.
func WithJIT() Option {
	return func(c *stateConfig) { c.jit = true }
}

// JITSupported reports whether the current build and platform support the optional JIT tier.
func JITSupported() bool {
	return vm.JITSupported()
}

func applyStateConfig(st *State, cfg *stateConfig) {
	if cfg.hasSeed {
		st.vm.SetSeed(cfg.seed)
	}
	if cfg.hasExtra {
		st.vm.SetExtra(cfg.extra)
	}
	if cfg.outSet {
		st.vm.SetOutput(cfg.out)
	}
	if cfg.errOutSet {
		st.vm.SetErrOutput(cfg.errOut)
	}
	if cfg.memLimit > 0 {
		st.vm.SetMemoryLimit(cfg.memLimit)
	}
	if cfg.allocHook != nil {
		st.vm.SetAllocHook(cfg.allocHook)
	}
	if cfg.warnFn != nil {
		st.vm.SetWarnHook(cfg.warnFn)
	}
	if cfg.ctx != nil {
		st.vm.SetContext(cfg.ctx)
	}
	if cfg.insnLimit > 0 {
		st.vm.SetInstructionLimit(cfg.insnLimit)
	}
	for _, fsys := range cfg.fsList {
		st.vm.AddFS(fsys)
	}
	if cfg.preloadLibs != 0 {
		st.vm.PreloadLibs(cfg.preloadLibs)
		_ = st.vm.ConsumeMemErr()
	}
	for _, p := range cfg.preloads {
		_ = st.Preload(p.name, p.loader)
	}
	if cfg.jit {
		st.vm.SetJITEnabled(true)
	}
}

// New creates a new Lua 5.5.1 State cloned rapidly from a compacted stdlib template.
// By default all standard libraries (LibAll) are opened; pass WithLibs to select a subset.
func New(opts ...Option) *State {
	var cfg stateConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	mask := LibAll
	if cfg.hasLibs {
		mask = cfg.libs
	}
	st := &State{}
	vm.NewStateInto(&st.vm, mask, cfg.noEnv)
	applyStateConfig(st, &cfg)
	return st
}

// Template is an immutable, compacted Arena snapshot of a preconfigured Lua 5.5.1 environment.
// Multiple goroutines may call (*Template).NewState concurrently to spawn isolated States in
// microseconds without repeating library registration.
type Template struct {
	raw *vm.Template
}

// NewTemplate builds a reusable Template snapshot by opening the selected standard libraries
// (default LibAll), applying options, and invoking setup (if non-nil) once.
func NewTemplate(setup func(s *State) error, opts ...Option) (*Template, error) {
	var cfg stateConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	mask := LibAll
	if cfg.hasLibs {
		mask = cfg.libs
	}
	st := &State{}
	rawTmpl, err := vm.BuildTemplateInto(&st.vm, mask, func(_ *vm.State) error {
		if cfg.noEnv {
			st.vm.SetNoEnv()
		} else {
			st.vm.ApplyPackageEnv()
		}
		if cfg.hasSeed {
			st.vm.SetSeed(cfg.seed)
		}
		if cfg.hasExtra {
			st.vm.SetExtra(cfg.extra)
		}
		if cfg.outSet {
			st.vm.SetOutput(cfg.out)
		}
		if cfg.errOutSet {
			st.vm.SetErrOutput(cfg.errOut)
		}
		if cfg.memLimit > 0 {
			st.vm.SetMemoryLimit(cfg.memLimit)
		}
		if cfg.allocHook != nil {
			st.vm.SetAllocHook(cfg.allocHook)
		}
		if cfg.warnFn != nil {
			st.vm.SetWarnHook(cfg.warnFn)
		}
		if cfg.ctx != nil {
			st.vm.SetContext(cfg.ctx)
		}
		if cfg.insnLimit > 0 {
			st.vm.SetInstructionLimit(cfg.insnLimit)
		}
		for _, fsys := range cfg.fsList {
			st.vm.AddFS(fsys)
		}
		if cfg.preloadLibs != 0 {
			st.vm.PreloadLibs(cfg.preloadLibs)
			if err := st.vm.ConsumeMemErr(); err != nil {
				return err
			}
		}
		for _, p := range cfg.preloads {
			if err := st.Preload(p.name, p.loader); err != nil {
				return err
			}
		}
		if cfg.jit {
			st.vm.SetJITEnabled(true)
		}
		if setup != nil {
			return setup(st)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Template{raw: rawTmpl}, nil
}

// NewState creates an isolated Lua 5.5.1 State cloned rapidly from t.
// Safe to call concurrently from multiple goroutines.
func (t *Template) NewState(opts ...Option) *State {
	if t == nil || t.raw == nil {
		return New(opts...)
	}
	var cfg stateConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	st := &State{}
	t.raw.CloneInto(&st.vm, cfg.noEnv)
	if cfg.hasLibs {
		st.vm.OpenLibs(cfg.libs)
	}
	applyStateConfig(st, &cfg)
	return st
}

// Close closes all remaining main-thread <close> variables, runs all remaining __gc
// finalizers in strict LIFO order, flushes and closes open files, and releases Arena pages
// (matching lua_close). Calling Close multiple times is safe and idempotent.
func (s *State) Close() error {
	if s == nil || s.closed {
		return nil
	}
	s.closed = true
	return s.vm.CloseWithError()
}

// JITEnabled reports whether the optional native JIT tier is active on this State.
func (s *State) JITEnabled() bool {
	if s == nil || s.closed {
		return false
	}
	return s.vm.JITEnabled()
}

// Raw returns the underlying *vm.State for advanced low-level integration (nil if closed).
func (s *State) Raw() *vm.State {
	if s == nil || s.closed {
		return nil
	}
	return &s.vm
}

// --- Per-State Configuration, Extra Space, Hooks & Diagnostics ---

// Version returns the Lua language version number implemented by this State (505, matching lua_version).
func (s *State) Version() float64 { return float64(VersionNum) }

// SetExtra stores an arbitrary host-defined per-State extension value (matching lua_getextraspace).
func (s *State) SetExtra(v any) { s.vm.SetExtra(v) }

// Extra returns the per-State extension value stored via WithExtra or SetExtra if assignable to T.
func (s *State) Extra[T any]() (T, bool) {
	var zero T
	v := s.vm.Extra()
	if v == nil {
		return zero, false
	}
	out, ok := v.(T)
	return out, ok
}

// Seed returns this State's current string hash seed.
func (s *State) Seed() uint32 { return s.vm.Seed() }

// SetSeed changes this State's string hash seed and rehashes existing strings and tables.
func (s *State) SetSeed(seed uint32) { s.vm.SetSeed(seed) }

// MakeSeed generates a fresh non-zero seed suitable for WithSeed or SetSeed (matching luaL_makeseed).
func MakeSeed() uint32 { return vm.MakeSeed() }

// SetOutput redirects print() output (passing nil silences output).
func (s *State) SetOutput(w io.Writer) { s.vm.SetOutput(w) }

// SetErrorOutput redirects default warn() output (passing nil silences stderr warnings).
func (s *State) SetErrorOutput(w io.Writer) { s.vm.SetErrOutput(w) }

// SetMemoryLimit sets or updates the per-State memory cap in bytes (<= 0 disables).
func (s *State) SetMemoryLimit(bytes int64) { s.vm.SetMemoryLimit(bytes) }

// MemoryLimit returns the configured per-State memory limit in bytes (0 = unlimited).
func (s *State) MemoryLimit() int64 { return s.vm.MemoryLimit() }

// MemoryUsage returns the current VM-accounted memory usage in bytes.
func (s *State) MemoryUsage() int64 { return s.vm.MemoryUsage() }

// SetAllocHook installs or clears a custom allocation hook (matching lua_setallocf).
func (s *State) SetAllocHook(fn AllocHook) { s.vm.SetAllocHook(fn) }

// AllocHook returns the currently installed allocation hook, or nil.
func (s *State) AllocHook() AllocHook { return s.vm.AllocHook() }

// SetWarnFunc installs or clears a custom Lua warning handler (matching lua_setwarnf).
func (s *State) SetWarnFunc(fn WarnFunc) { s.vm.SetWarnHook(fn) }

// WarnFunc returns the currently installed warning handler, or nil.
func (s *State) WarnFunc() WarnFunc { return s.vm.WarnHook() }

// SetWarnings enables or disables default warning emission (equivalent to warn("@on") / warn("@off")).
func (s *State) SetWarnings(on bool) { s.vm.SetWarnings(on) }

// Warning emits a streaming Lua warning message (matching lua_warning).
func (s *State) Warning(msg string, toCont bool) { s.vm.Warning(msg, toCont) }

// SetAtPanic installs a callback invoked on unprotected errors and returns the previous callback
// (matching lua_atpanic).
func (s *State) SetAtPanic(fn PanicFunc) PanicFunc {
	var rawFn vm.PanicFunc
	if fn != nil {
		rawFn = func(raw *vm.State, err error) {
			fn(fromVM(raw), err)
		}
	}
	prev := s.vm.SetAtPanic(rawFn)
	if prev == nil {
		return nil
	}
	return func(st *State, err error) {
		prev(&st.vm, err)
	}
}

// SetContext attaches or clears the cancellation context for subsequent execution.
func (s *State) SetContext(ctx context.Context) { s.vm.SetContext(ctx) }

// SetInstructionLimit sets or clears the VM instruction budget (<= 0 disables) and resets the counter.
func (s *State) SetInstructionLimit(limit int64) { s.vm.SetInstructionLimit(limit) }

// ResetInstructionCount resets the executed instruction counter to 0.
func (s *State) ResetInstructionCount() { s.vm.ResetInstructionCount() }

// InstructionsExecuted returns the number of VM instructions counted while an instruction limit is active.
func (s *State) InstructionsExecuted() int64 { return s.vm.InstructionsExecuted() }

// CheckStack ensures the active thread can accommodate at least extra additional stack slots
// (matching lua_checkstack).
func (s *State) CheckStack(extra int) bool { return s.vm.CheckStack(nil, extra) }

// Owns reports whether v is a valid Value usable in this State.
func (s *State) Owns(v Value) bool { return s.vm.Owns(v) }

// ToPointer returns a unique opaque address for collectable objects, light userdata,
// and functions, or 0 for nil/boolean/number/none (matching lua_topointer).
func (s *State) ToPointer(v Value) uintptr { return s.vm.ToPointer(v) }

// --- Standard Libraries & Module System ---

// OpenLibs opens the selected standard libraries on s (idempotent per library).
func (s *State) OpenLibs(mask LibMask) error {
	s.vm.OpenLibs(mask)
	return s.vm.ConsumeMemErr()
}

// PreloadLibs registers lazy loaders for the selected standard libraries into package.preload.
func (s *State) PreloadLibs(mask LibMask) error {
	s.vm.PreloadLibs(mask)
	return s.vm.ConsumeMemErr()
}

// OpenSelectedLibs opens loadMask standard libraries immediately and registers preloadMask
// standard libraries lazily in package.preload (matching luaL_openselectedlibs).
func (s *State) OpenSelectedLibs(loadMask, preloadMask LibMask) error {
	return s.vm.OpenSelectedLibs(loadMask, preloadMask)
}

// RequireLib mirrors PUC-Rio luaL_requiref: if package.loaded[name] is absent or falsy,
// invokes loader(s, [String(name)]), caches the result in package.loaded[name], and
// optionally sets _G[name] when global is true.
func (s *State) RequireLib(name string, loader GoFunc, global bool) (Value, error) {
	if loader == nil {
		return vm.NilValue(), fmt.Errorf("moelua: RequireLib %q requires a non-nil loader", name)
	}
	nf := &vm.NativeFunc{
		Name:        name,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			return loader(fromVM(raw), args)
		},
	}
	return s.vm.RequireLib(name, nf, global)
}

// AddFS registers an io/fs.FS module searcher into package.searchers.
func (s *State) AddFS(fsys fs.FS) { s.vm.AddFS(fsys) }

// AddSearcher appends a custom Go searcher function to package.searchers.
func (s *State) AddSearcher(name string, fn GoFunc) error {
	if fn == nil {
		return nil
	}
	v, err := s.NewFunc(name, fn)
	if err != nil {
		return err
	}
	return s.vm.AddSearcherValue(v)
}

// Preload registers a Go module loader into package.preload[name]. Passing nil removes it.
func (s *State) Preload(name string, loader GoFunc) error {
	if loader == nil {
		if pt := s.vm.PreloadTable(); pt != nil {
			pt.RawDeleteGoString(&s.vm, name)
		}
		return s.vm.ConsumeMemErr()
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	ls, err := s.vm.TryIntern(name)
	if err != nil {
		return err
	}
	s.vm.PinTemp(vm.StringValue(ls))
	v, err := s.NewFunc(name, loader)
	if err != nil {
		return err
	}
	s.vm.PinTemp(v)
	if pt := s.vm.PreloadTable(); pt != nil {
		pt.RawSetStr(&s.vm, ls, v)
	}
	return s.vm.ConsumeMemErr()
}

// --- Globals ---

// GetGlobal retrieves _G[name], honoring __index metamethods (matching lua_getglobal).
func (s *State) GetGlobal(name string) (Value, error) {
	return s.vm.GetGlobalMM(name)
}

// SetGlobal assigns _G[name] = v, honoring __newindex metamethods (matching lua_setglobal).
func (s *State) SetGlobal(name string, v Value) error {
	return s.vm.SetGlobalMM(name, v)
}

// --- Metamethod-Aware Indexing (Arbitrary Target Values) ---

// Index evaluates target[key] honoring __index metamethods for any Lua Value
// (table, userdata, string, or primitive with a metatable), matching lua_gettable.
func (s *State) Index(target, key Value) (Value, error) {
	return s.vm.TableGet(target, key)
}

// SetIndex assigns target[key] = val honoring __newindex metamethods for any Lua Value
// (matching lua_settable).
func (s *State) SetIndex(target, key, val Value) error {
	return s.vm.TableSet(target, key, val)
}

// Field evaluates target[key] honoring __index metamethods for any Lua Value (matching lua_getfield).
func (s *State) Field(target Value, key string) (Value, error) {
	return s.vm.TableField(target, key)
}

// SetField assigns target[key] = val honoring __newindex metamethods for any Lua Value (matching lua_setfield).
func (s *State) SetField(target Value, key string, val Value) error {
	return s.vm.TableSetField(target, key, val)
}

// IndexInt evaluates target[i] honoring __index metamethods for any Lua Value (matching lua_geti).
func (s *State) IndexInt(target Value, i int64) (Value, error) {
	return s.vm.TableGetInt(target, i)
}

// SetIndexInt assigns target[i] = val honoring __newindex metamethods for any Lua Value (matching lua_seti).
func (s *State) SetIndexInt(target Value, i int64, val Value) error {
	return s.vm.TableSetInt(target, i, val)
}

// --- Go Functions & Closures ---

// NewFunc wraps fn as a Lua callable closure capturing optional upvals (up to 255),
// matching lua_pushcclosure.
func (s *State) NewFunc(name string, fn GoFunc, upvals ...Value) (Value, error) {
	if fn == nil {
		return vm.NilValue(), nil
	}
	return s.vm.TryNewClosure(&vm.NativeFunc{
		Name:        name,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			return fn(fromVM(raw), args)
		},
	}, upvals...)
}

// NewFunc1 wraps single-return fn as a zero-allocation Lua callable closure capturing
// optional upvals (up to 255).
func (s *State) NewFunc1(name string, fn GoFunc1, upvals ...Value) (Value, error) {
	if fn == nil {
		return vm.NilValue(), nil
	}
	return s.vm.TryNewClosure(&vm.NativeFunc{
		Name:        name,
		Collectable: true,
		FastFn: func(raw *vm.State, args []vm.Value) (vm.Value, error) {
			return fn(fromVM(raw), args)
		},
	}, upvals...)
}

// RegisterFunc creates a GoFunc closure (with optional upvals) and installs it in _G[name].
func (s *State) RegisterFunc(name string, fn GoFunc, upvals ...Value) error {
	if fn == nil {
		return nil
	}
	v, err := s.NewFunc(name, fn, upvals...)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// RegisterFunc1 creates a zero-allocation GoFunc1 closure (with optional upvals) and
// installs it in _G[name].
func (s *State) RegisterFunc1(name string, fn GoFunc1, upvals ...Value) error {
	if fn == nil {
		return nil
	}
	v, err := s.NewFunc1(name, fn, upvals...)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// CurrentUpvalue returns the 1-based upvalue idx of the currently executing Go closure
// (matching lua_upvalueindex).
func (s *State) CurrentUpvalue(idx int) (Value, bool) {
	return s.vm.CurrentUpvalue(idx)
}

// SetCurrentUpvalue updates the 1-based upvalue idx of the currently executing Go closure.
func (s *State) SetCurrentUpvalue(idx int, val Value) bool {
	return s.vm.SetCurrentUpvalue(idx, val)
}

// --- Arithmetic, Comparison, Concatenation & Length ---

// Arith performs a Lua 5.5 arithmetic or bitwise operation honoring metamethods
// (matching lua_arith). For unary OpUnm and OpBNot, b is ignored.
func (s *State) Arith(op ArithOp, a, b Value) (Value, error) {
	return s.vm.Arith(op, a, b)
}

// Compare compares two Lua values honoring metamethods (matching lua_compare).
func (s *State) Compare(op CompareOp, a, b Value) (bool, error) {
	return s.vm.Compare(op, a, b)
}

// Concat concatenates vals right-to-left honoring __concat metamethods (matching lua_concat).
func (s *State) Concat(vals ...Value) (Value, error) {
	return s.vm.Concat(vals...)
}

// Len evaluates the Lua length operator #v honoring __len metamethods (matching lua_len).
func (s *State) Len(v Value) (Value, error) {
	return s.vm.ValueLen(v)
}

// RawLen returns the raw length of v without metamethods (matching lua_rawlen).
func (s *State) RawLen(v Value) int64 {
	return s.vm.RawLen(v)
}

// RawEqual implements Lua 5.5 rawequal(a, b) (matching lua_rawequal).
func (s *State) RawEqual(a, b Value) bool {
	return s.vm.RawEqual(a, b)
}

// --- Calls, Protected Calls, Continuations, Yield & Native <close> ---

// Call invokes a Lua function, GoFunc, or callable table/userdata with args (matching lua_call).
func (s *State) Call(fn Value, args ...Value) ([]Value, error) {
	return s.vm.Call(fn, args...)
}

// Call1 invokes fn(args...) and returns its first result (or Nil() if none) with zero
// return-slice allocation on the hot Lua closure path.
func (s *State) Call1(fn Value, args ...Value) (Value, error) {
	return s.vm.Call1(fn, args...)
}

// PCall invokes fn(args...) in protected mode with optional message handler msgh (pass Nil()
// for no handler), matching lua_pcall. Protected Lua errors are returned as *LuaError
// (inspectable via errors.AsType[*LuaError](err) for Kind and Val).
func (s *State) PCall(fn Value, msgh Value, args ...Value) ([]Value, error) {
	res, status, errObj, abortErr := s.vm.CallProtectedKind(fn, msgh, args...)
	if abortErr != nil {
		return nil, abortErr
	}
	if status != ErrOK {
		return nil, s.vm.NewLuaError(status, errObj)
	}
	return res, nil
}

func wrapCont(cont ContFunc) vm.NativeContFunc {
	if cont == nil {
		return nil
	}
	return func(raw *vm.State, status vm.ErrorKind, _ int64, args []vm.Value) ([]vm.Value, error) {
		return cont(fromVM(raw), status, args)
	}
}

// IsYieldable reports whether the active thread can yield (matching lua_isyieldable).
func (s *State) IsYieldable() bool {
	return s.vm.IsYieldable()
}

// Yield suspends the active coroutine with vals (matching lua_yield).
func (s *State) Yield(vals ...Value) ([]Value, error) {
	return s.vm.Yield(vals...)
}

// YieldCont suspends the active coroutine with vals and schedules cont(s, ErrYield, resumeArgs)
// to execute when resumed (matching lua_yieldk).
func (s *State) YieldCont(vals []Value, cont ContFunc) ([]Value, error) {
	return s.vm.YieldCont(0, wrapCont(cont), vals...)
}

// CallCont invokes fn(args...) yieldably with continuation cont (matching lua_callk).
// If the callee yields, CallCont returns (nil, err) matching errors.Is(err, ErrYielded);
// the caller must return that error immediately.
func (s *State) CallCont(fn Value, args []Value, cont ContFunc) ([]Value, error) {
	return s.vm.CallCont(fn, args, 0, wrapCont(cont))
}

// PCallCont invokes fn(args...) in protected mode with optional message handler msgh and
// yieldable continuation cont (matching lua_pcallk). If the callee yields, returns (nil, err)
// matching errors.Is(err, ErrYielded); protected Lua errors are returned as *LuaError.
func (s *State) PCallCont(fn Value, msgh Value, args []Value, cont ContFunc) ([]Value, error) {
	res, status, errObj, err := s.vm.PCallCont(fn, msgh, args, 0, wrapCont(cont))
	if err != nil {
		return nil, err
	}
	if status != ErrOK {
		return nil, s.vm.NewLuaError(status, errObj)
	}
	return res, nil
}

// MarkToBeClosed registers v as a to-be-closed resource owned by the current native call
// at caller-chosen logical slot (matching lua_toclose).
func (s *State) MarkToBeClosed(v Value, slot int) error {
	return s.vm.MarkNativeTBC(v, slot)
}

// CloseSlot closes all native to-be-closed resources at or above logical slot in strict
// LIFO order (matching lua_closeslot).
func (s *State) CloseSlot(slot int) error {
	return s.vm.CloseNativeSlot(slot)
}

// CloseValue directly invokes v's __close metamethod with errObj (pass Nil() for normal close).
func (s *State) CloseValue(v Value, errObj Value) error {
	return s.vm.CloseValue(v, errObj, !errObj.IsNoneOrNil())
}

// --- Chunks, Loading, Dumping & Execution ---

// Chunk is an immutable, verified Lua 5.5.1 compiled bytecode prototype.
// A single *Chunk may be loaded into any number of independent States concurrently.
type Chunk struct {
	proto *bytecode.Proto
}

// Compile compiles Lua 5.5.1 source text into a verified immutable *Chunk.
func Compile(name, src string) (*Chunk, error) {
	p, err := compiler.Compile(name, src)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// CompileReader streams Lua 5.5.1 source text from r into a verified immutable *Chunk.
func CompileReader(name string, r io.Reader) (*Chunk, error) {
	p, err := compiler.CompileReader(name, r)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// LoadChunk decodes and verifies a PUC-Rio Lua 5.5.1 binary chunk.
func LoadChunk(binary []byte) (*Chunk, error) {
	p, err := bytecode.Undump(binary)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// LoadChunkReader streams and verifies a PUC-Rio Lua 5.5.1 binary chunk from r.
func LoadChunkReader(r io.Reader) (*Chunk, error) {
	p, err := bytecode.UndumpReader(r)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// Dump serializes the chunk into PUC-Rio Lua 5.5.1 binary bytecode format.
func (c *Chunk) Dump(strip bool) ([]byte, error) {
	if c == nil || c.proto == nil {
		return nil, fmt.Errorf("moelua: nil chunk")
	}
	return bytecode.Dump(c.proto, strip)
}

// DumpTo streams the chunk in PUC-Rio Lua 5.5.1 binary bytecode format directly to w.
func (c *Chunk) DumpTo(w io.Writer, strip bool) error {
	if c == nil || c.proto == nil {
		return fmt.Errorf("moelua: nil chunk")
	}
	return bytecode.DumpTo(w, c.proto, strip)
}

// Proto returns the underlying *bytecode.Proto for read-only inspection.
func (c *Chunk) Proto() *bytecode.Proto {
	if c == nil {
		return nil
	}
	return c.proto
}

// Compile compiles Lua 5.5.1 source text into a *Chunk while honoring this State's
// memory limit, cancellation context, and instruction budget.
func (s *State) Compile(name, src string) (*Chunk, error) {
	p, err := s.vm.CompileString(name, src)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// CompileReader streams Lua 5.5.1 source text from r into a *Chunk while honoring this
// State's memory limit, cancellation context, and instruction budget.
func (s *State) CompileReader(name string, r io.Reader) (*Chunk, error) {
	p, err := s.vm.CompileReader(name, r)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// Load instantiates an immutable *Chunk as a Lua closure bound to this State's _ENV.
func (s *State) Load(chunk *Chunk) (Value, error) {
	if chunk == nil || chunk.proto == nil {
		return vm.NilValue(), fmt.Errorf("moelua: nil chunk")
	}
	cl, err := s.vm.Load(chunk.proto)
	if err != nil {
		return vm.NilValue(), err
	}
	return vm.ClosureValue(cl), nil
}

// LoadString loads a Lua chunk from src honoring optional mode (default LoadModeAny = "bt")
// without stripping BOM or shebang headers (matching luaL_loadbufferx).
func (s *State) LoadString(chunkName, src string, mode ...LoadMode) (Value, error) {
	if chunkName == "" {
		chunkName = src
	}
	return s.vm.LoadBytesWithMode([]byte(src), chunkName, resolveLoadMode(mode))
}

// LoadBytes loads a Lua chunk from data honoring optional mode (default LoadModeAny = "bt")
// without stripping BOM or shebang headers (matching luaL_loadbufferx).
func (s *State) LoadBytes(chunkName string, data []byte, mode ...LoadMode) (Value, error) {
	return s.vm.LoadBytesWithMode(data, chunkName, resolveLoadMode(mode))
}

// LoadReader streams a Lua chunk from r honoring optional mode (default LoadModeAny = "bt")
// without stripping BOM or shebang headers (matching lua_load).
func (s *State) LoadReader(chunkName string, r io.Reader, mode ...LoadMode) (Value, error) {
	return s.vm.LoadReaderWithMode(r, chunkName, resolveLoadMode(mode))
}

// LoadFile loads a Lua chunk from filename (or stdin when filename is "") honoring optional mode
// (default LoadModeAny = "bt") and stripping UTF-8 BOM and initial '#' shebang lines
// (matching luaL_loadfilex).
func (s *State) LoadFile(filename string, mode ...LoadMode) (Value, error) {
	return s.vm.LoadFileWithMode(filename, resolveLoadMode(mode))
}

// Dump serializes Lua closure fn into Lua 5.5.1 binary bytecode (matching lua_dump).
func (s *State) Dump(fn Value, strip bool) ([]byte, error) {
	return s.vm.Dump(fn, strip)
}

// DumpTo streams Lua closure fn as Lua 5.5.1 binary bytecode into w (matching lua_dump).
func (s *State) DumpTo(fn Value, w io.Writer, strip bool) error {
	return s.vm.DumpTo(fn, w, strip)
}

// DoString compiles and executes Lua source snippet src. Optional chunkName defaults to "=(dostring)".
func (s *State) DoString(src string, chunkName ...string) ([]Value, error) {
	name := "=(dostring)"
	if len(chunkName) > 0 && chunkName[0] != "" {
		name = chunkName[0]
	}
	fn, err := s.vm.LoadBytesWithMode([]byte(src), name, "bt")
	if err != nil {
		return nil, err
	}
	return s.vm.Call(fn)
}

// DoBytes loads and executes raw Lua text or binary bytes (stripping UTF-8 BOM and leading '#' line).
func (s *State) DoBytes(chunkName string, data []byte) ([]Value, error) {
	fn, err := s.vm.LoadChunk(data, chunkName)
	if err != nil {
		return nil, err
	}
	return s.vm.Call(fn)
}

// DoReader streams and executes a Lua text or binary chunk from r (stripping UTF-8 BOM and leading '#' line).
func (s *State) DoReader(chunkName string, r io.Reader) ([]Value, error) {
	fn, err := s.vm.LoadChunkReader(r, chunkName)
	if err != nil {
		return nil, err
	}
	return s.vm.Call(fn)
}

// DoFile loads and executes a Lua source or binary file (stripping UTF-8 BOM and leading '#' line).
func (s *State) DoFile(path string) ([]Value, error) {
	fn, err := s.vm.LoadFileWithMode(path, "bt")
	if err != nil {
		return nil, err
	}
	return s.vm.Call(fn)
}
