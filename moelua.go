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
type LoadMode = vm.LoadMode

const (
	LoadModeAny    LoadMode = vm.LoadModeAny
	LoadModeBinary LoadMode = vm.LoadModeBinary
	LoadModeText   LoadMode = vm.LoadModeText
)

func resolveLoadMode(mode []LoadMode) LoadMode {
	if len(mode) > 0 && mode[0] != "" {
		return mode[0]
	}
	return LoadModeAny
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

// ArithOp identifies one of the 14 Lua 5.5.1 arithmetic or bitwise operators (lua.h LUA_OP*).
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

// CompareOp identifies one of the 3 Lua 5.5.1 comparison operators (lua.h LUA_OP*).
type CompareOp = vm.CompareOp

const (
	OpEq CompareOp = vm.CompareEQ
	OpLt CompareOp = vm.CompareLT
	OpLe CompareOp = vm.CompareLE
)

// GoFunc is a Go function callable from Lua.
type GoFunc func(s *State, args []Value) ([]Value, error)

// GoFunc1 is a zero-allocation single-return Go function callable from Lua.
type GoFunc1 func(s *State, args []Value) (Value, error)

// ContFunc is invoked when a coroutine resumes after yielding inside YieldCont,
// CallCont, or PCallCont (matching PUC-Rio lua_KFunction; Go closures capture context directly).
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
// State implements io.Closer.
type State struct {
	vm vm.State // zero-overhead identical layout for checkptr-safe fromVM()
}

var _ [unsafe.Sizeof(vm.State{})]byte = [unsafe.Sizeof(State{})]byte{}
var _ io.Closer = (*State)(nil)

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

// WithErrorOutput redirects Lua warn() output to w (passing nil silences stderr warnings).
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
	return func(c *stateConfig) {
		c.hasLibs = true
		c.libs = mask
	}
}

// WithPreloadLibs registers lazy loaders for the selected standard libraries into package.preload.
func WithPreloadLibs(mask LibMask) Option {
	return func(c *stateConfig) { c.preloadLibs |= mask }
}

// WithPreload registers a Go module loader into package.preload[name] on the created State or Template.
func WithPreload(name string, loader GoFunc) Option {
	return func(c *stateConfig) {
		c.preloads = append(c.preloads, preloadSpec{name: name, loader: loader})
	}
}

// WithJIT opts this State into the optional native JIT execution tier on supported platforms.
func WithJIT() Option {
	return func(c *stateConfig) { c.jit = true }
}

// MakeSeed generates a randomized per-State string hash seed (matching luaL_makeseed).
func MakeSeed() uint32 { return vm.MakeSeed() }

// JITSupported reports whether the current build/platform supports the optional JIT tier.
func JITSupported() bool { return vm.JITSupported() }

func applyStateConfig(st *State, cfg *stateConfig) {
	if cfg.outSet {
		st.vm.SetOutput(cfg.out)
	}
	if cfg.errOutSet {
		st.vm.SetErrOutput(cfg.errOut)
	}
	if cfg.warnFn != nil {
		st.vm.SetWarnHook(cfg.warnFn)
	}
	if cfg.hasExtra {
		st.vm.SetExtra(cfg.extra)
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
	if cfg.memLimit > 0 {
		st.vm.SetMemoryLimit(cfg.memLimit)
	}
	if cfg.allocHook != nil {
		st.vm.SetAllocHook(cfg.allocHook)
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
	st := new(State)
	mask := LibAll
	if cfg.hasLibs {
		mask = cfg.libs
	}
	if cfg.hasSeed {
		vm.NewStateInto(&st.vm, LibNone, cfg.noEnv)
		st.vm.SetSeed(cfg.seed)
		if mask != LibNone {
			st.vm.OpenLibs(mask)
			_ = st.vm.ConsumeMemErr()
		}
	} else {
		vm.NewStateInto(&st.vm, mask, cfg.noEnv)
	}
	applyStateConfig(st, &cfg)
	return st
}

// Template is an immutable, compacted Arena snapshot of a preconfigured Lua 5.5.1 environment.
// Multiple goroutines may call (*Template).NewState concurrently to spawn isolated States.
type Template struct {
	raw *vm.Template
}

// NewTemplate builds a reusable Template snapshot by opening the selected standard libraries
// (default LibAll; override with WithLibs), applying any WithFS / WithPreload options, and
// invoking setup (if non-nil) once to register custom host libraries or Lua helpers.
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
	rawTmpl, err := vm.BuildTemplate(mask, func(raw *vm.State) error {
		st := fromVM(raw)
		if cfg.hasSeed {
			raw.SetSeed(cfg.seed)
		}
		if cfg.noEnv {
			raw.SetNoEnv()
		} else if setup != nil {
			raw.ApplyPackageEnv()
		}
		if cfg.outSet {
			raw.SetOutput(cfg.out)
		}
		if cfg.errOutSet {
			raw.SetErrOutput(cfg.errOut)
		}
		if cfg.warnFn != nil {
			raw.SetWarnHook(cfg.warnFn)
		}
		if cfg.hasExtra {
			raw.SetExtra(cfg.extra)
		}
		if cfg.ctx != nil {
			raw.SetContext(cfg.ctx)
		}
		if cfg.insnLimit > 0 {
			raw.SetInstructionLimit(cfg.insnLimit)
		}
		for _, fsys := range cfg.fsList {
			raw.AddFS(fsys)
		}
		if cfg.preloadLibs != 0 {
			raw.PreloadLibs(cfg.preloadLibs)
			if err := raw.ConsumeMemErr(); err != nil {
				return err
			}
		}
		for _, p := range cfg.preloads {
			if err := st.Preload(p.name, p.loader); err != nil {
				return err
			}
		}
		if cfg.jit {
			raw.SetJITEnabled(true)
		}
		if cfg.memLimit > 0 {
			raw.SetMemoryLimit(cfg.memLimit)
		}
		if cfg.allocHook != nil {
			raw.SetAllocHook(cfg.allocHook)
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
	st := new(State)
	t.raw.CloneInto(&st.vm, cfg.noEnv)
	if cfg.hasSeed {
		st.vm.SetSeed(cfg.seed)
	}
	if cfg.hasLibs {
		st.vm.OpenLibs(cfg.libs)
		_ = st.vm.ConsumeMemErr()
	}
	applyStateConfig(st, &cfg)
	return st
}

// --- State Lifecycle, Metadata & Controls ---

// Version returns the Lua numeric version (505, matching lua_version).
func (s *State) Version() float64 { return float64(VersionNum) }

// Close closes remaining main-thread <close> variables, executes all remaining __gc finalizers
// in strict LIFO order, flushes and closes open files, and releases Arena pages. Idempotent.
func (s *State) Close() error {
	if s == nil || s.vm.IsClosed() {
		return nil
	}
	return s.vm.CloseWithError()
}

func (s *State) notifyPanic(err error) error {
	if err == nil {
		return nil
	}
	return s.vm.NotifyAtPanic(err)
}

// JITEnabled reports whether the optional native JIT tier is active on s.
func (s *State) JITEnabled() bool { return s.vm.JITEnabled() }

// SetOutput redirects Lua print() output to w.
func (s *State) SetOutput(w io.Writer) { s.vm.SetOutput(w) }

// SetErrorOutput redirects Lua warn() output to w.
func (s *State) SetErrorOutput(w io.Writer) { s.vm.SetErrOutput(w) }

// MemoryLimit returns the configured per-State memory cap in bytes (0 if disabled).
func (s *State) MemoryLimit() int64 { return s.vm.MemoryLimit() }

// SetMemoryLimit sets or updates the per-State memory cap in bytes (<= 0 disables).
func (s *State) SetMemoryLimit(bytes int64) { s.vm.SetMemoryLimit(bytes) }

// MemoryUsage returns the total VM-accounted memory usage in bytes (including external strings).
func (s *State) MemoryUsage() int64 { return s.vm.MemoryUsage() }

// AllocHook returns the currently installed allocation hook (or nil, matching lua_getallocf).
func (s *State) AllocHook() AllocHook { return s.vm.AllocHook() }

// SetAllocHook installs or clears the allocation hook (matching lua_setallocf).
func (s *State) SetAllocHook(fn AllocHook) { s.vm.SetAllocHook(fn) }

// SetWarnFunc installs or clears the Lua warning handler (matching lua_setwarnf).
func (s *State) SetWarnFunc(fn WarnFunc) { s.vm.SetWarnHook(fn) }

// Warning emits a Lua 5.5.1 warning message honoring @on/@off control messages and toCont
// concatenation (matching lua_warning).
func (s *State) Warning(msg string, toCont bool) { s.vm.Warning(msg, toCont) }

// AtPanic installs fn as the unprotected-error panic callback and returns the previous callback
// (matching lua_atpanic).
func (s *State) AtPanic(fn PanicFunc) PanicFunc {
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

// SetExtra stores an arbitrary host-defined per-State extension value (matching lua_getextraspace).
func (s *State) SetExtra(v any) { s.vm.SetExtra(v) }

// Extra retrieves the per-State extension value stored via WithExtra or SetExtra if assignable to T.
func (s *State) Extra[T any]() (T, bool) {
	v, ok := s.vm.Extra().(T)
	return v, ok
}

// SetContext attaches or clears the cancellation context for subsequent execution.
func (s *State) SetContext(ctx context.Context) { s.vm.SetContext(ctx) }

// SetInstructionLimit sets or clears the VM instruction budget (<= 0 disables) and resets the counter.
func (s *State) SetInstructionLimit(limit int64) { s.vm.SetInstructionLimit(limit) }

// ResetInstructionCount resets the executed instruction counter to 0.
func (s *State) ResetInstructionCount() { s.vm.ResetInstructionCount() }

// InstructionsExecuted returns the number of VM instructions executed while a budget is active.
func (s *State) InstructionsExecuted() int64 { return s.vm.InstructionsExecuted() }

// CheckStack ensures the active thread has at least extra free stack slots (matching lua_checkstack).
func (s *State) CheckStack(extra int) bool { return s.vm.CheckStack(extra) }

// CheckStackMsg ensures the active thread has at least extra free stack slots, raising a
// "stack overflow" error (suffixed with " ("+msg+")" when msg != "") on failure
// (matching lauxlib.c:luaL_checkstack).
func (s *State) CheckStackMsg(extra int, msg string) error {
	return s.notifyPanic(s.vm.CheckStackMsg(extra, msg))
}

// Owns reports whether v is a valid Value usable in s.
func (s *State) Owns(v Value) bool { return s.vm.Owns(v) }

// ToPointer returns a unique opaque address for collectable objects, functions, and light
// userdata, or 0 for nil/boolean/number/none (matching lua_topointer).
func (s *State) ToPointer(v Value) uintptr { return s.vm.ToPointer(v) }

// --- Standard Libraries & Module System ---

// OpenLibs opens the selected Lua 5.5.1 standard libraries on s (idempotent per library).
func (s *State) OpenLibs(mask LibMask) error {
	s.vm.OpenLibs(mask)
	return s.notifyPanic(s.vm.ConsumeMemErr())
}

// PreloadLibs registers lazy loaders for the selected standard libraries into package.preload.
func (s *State) PreloadLibs(mask LibMask) error {
	s.vm.PreloadLibs(mask)
	return s.notifyPanic(s.vm.ConsumeMemErr())
}

// OpenSelectedLibs opens load immediately and registers lazy loaders for preload &^ load
// into registry._PRELOAD (matching Lua 5.5.1 luaL_openselectedlibs).
func (s *State) OpenSelectedLibs(load, preload LibMask) error {
	return s.notifyPanic(s.vm.OpenSelectedLibs(load, preload))
}

// AddFS registers an io/fs.FS module searcher into package.searchers.
func (s *State) AddFS(fsys fs.FS) { s.vm.AddFS(fsys) }

// AddSearcher appends a custom Go searcher function to package.searchers.
func (s *State) AddSearcher(name string, fn GoFunc) error {
	if fn == nil {
		return s.notifyPanic(fmt.Errorf("moelua: AddSearcher %q requires a non-nil searcher", name))
	}
	v, err := s.NewFunc(name, fn)
	if err != nil {
		return err
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(v)
	return s.notifyPanic(s.vm.AddSearcherValue(v))
}

// Preload registers a Go module loader into registry._PRELOAD[name] for lazy require().
// Passing a nil loader removes any existing preload entry for name.
func (s *State) Preload(name string, loader GoFunc) error {
	if loader == nil {
		if pt := s.vm.PreloadTable(); pt != nil {
			pt.RawDeleteGoString(&s.vm, name)
		}
		return s.notifyPanic(s.vm.ConsumeMemErr())
	}
	return s.notifyPanic(s.vm.Preload(name, &vm.NativeFunc{
		Name:        name,
		HostFn:      loader,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			return loader(fromVM(raw), args)
		},
	}))
}

// RequireLib mirrors PUC-Rio Lua 5.5.1 lauxlib.c:luaL_requiref: reads registry._LOADED[name]
// honoring metamethods, invokes loader(s, [String(name)]) if falsy, stores its return value
// verbatim into registry._LOADED[name], and optionally assigns _G[name] when global is true.
func (s *State) RequireLib(name string, loader GoFunc, global bool) (Value, error) {
	if loader == nil {
		return vm.NilValue(), s.notifyPanic(fmt.Errorf("moelua: RequireLib %q requires a non-nil loader", name))
	}
	v, err := s.vm.RequireLib(name, &vm.NativeFunc{
		Name:        name,
		HostFn:      loader,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			return loader(fromVM(raw), args)
		},
	}, global)
	return v, s.notifyPanic(err)
}

// --- Precompiled Chunks, Loading & Dumping ---

// Chunk is an immutable, verified Lua 5.5.1 compiled bytecode prototype that may be loaded
// concurrently into any number of independent States.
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

// LoadChunk decodes and verifies a PUC-Rio Lua 5.5.1 binary chunk into an immutable *Chunk.
func LoadChunk(binary []byte) (*Chunk, error) {
	p, err := bytecode.Undump(binary)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// LoadChunkReader streams and verifies a PUC-Rio Lua 5.5.1 binary chunk from r into a *Chunk.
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

// Compile compiles Lua 5.5.1 source text into a *Chunk while honoring s's memory limit,
// cancellation context, and instruction budget.
func (s *State) Compile(name, src string) (*Chunk, error) {
	p, err := s.vm.CompileString(name, src)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// CompileReader streams Lua 5.5.1 source text from r into a *Chunk while honoring s's controls.
func (s *State) CompileReader(name string, r io.Reader) (*Chunk, error) {
	p, err := s.vm.CompileReader(name, r)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// Load instantiates an immutable *Chunk as a Lua closure bound to s's _ENV.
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

// LoadBytes compiles or undumps a Lua 5.5.1 chunk from data without BOM/shebang stripping
// (matching luaL_loadbufferx). Optional mode defaults to LoadModeAny ("bt").
func (s *State) LoadBytes(chunkName string, data []byte, mode ...LoadMode) (Value, error) {
	return s.vm.LoadBytes(chunkName, data, resolveLoadMode(mode))
}

// LoadString compiles or undumps a Lua 5.5.1 chunk from src without BOM/shebang stripping
// (matching luaL_loadbufferx). Optional mode defaults to LoadModeAny ("bt").
func (s *State) LoadString(chunkName, src string, mode ...LoadMode) (Value, error) {
	return s.vm.LoadString(chunkName, src, resolveLoadMode(mode))
}

// LoadReader streams a text or binary Lua 5.5.1 chunk from r without BOM/shebang stripping
// (matching lua_load). Optional mode defaults to LoadModeAny ("bt").
func (s *State) LoadReader(chunkName string, r io.Reader, mode ...LoadMode) (Value, error) {
	return s.vm.LoadReader(chunkName, r, resolveLoadMode(mode))
}

// LoadFile opens and loads a Lua 5.5.1 file (or stdin when path == ""), stripping UTF-8 BOM
// and an optional leading '#' comment line (matching lauxlib.c:luaL_loadfilex).
func (s *State) LoadFile(path string, mode ...LoadMode) (Value, error) {
	return s.vm.LoadFile(path, resolveLoadMode(mode))
}

// Dump serializes a Lua closure to Lua 5.5.1 binary bytecode (matching lua_dump).
func (s *State) Dump(fn Value, strip bool) ([]byte, error) { return s.vm.Dump(fn, strip) }

// DumpTo writes Lua 5.5.1 binary bytecode of a Lua closure to w (matching lua_dump).
func (s *State) DumpTo(fn Value, w io.Writer, strip bool) error { return s.vm.DumpTo(fn, w, strip) }

// DoString compiles and executes a Lua 5.5.1 source string. Optional chunkName defaults to "=(dostring)".
func (s *State) DoString(src string, chunkName ...string) ([]Value, error) {
	name := "=(dostring)"
	if len(chunkName) > 0 && chunkName[0] != "" {
		name = chunkName[0]
	}
	fn, err := s.vm.LoadString(name, src, LoadModeAny)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoBytes loads and executes raw Lua text or binary bytes.
func (s *State) DoBytes(chunkName string, data []byte) ([]Value, error) {
	fn, err := s.vm.LoadBytes(chunkName, data, LoadModeAny)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoReader streams and executes a Lua 5.5.1 text or binary chunk from r.
func (s *State) DoReader(chunkName string, r io.Reader) ([]Value, error) {
	fn, err := s.vm.LoadReader(chunkName, r, LoadModeAny)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoFile loads and executes a Lua 5.5.1 source or binary file (stripping UTF-8 BOM and '#' line).
func (s *State) DoFile(path string) ([]Value, error) {
	fn, err := s.vm.LoadFile(path, LoadModeAny)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// --- Calls, Continuations & To-Be-Closed Slots ---

// Call invokes a Lua closure, GoFunc, or callable value with args (matching lua_call).
func (s *State) Call(fn Value, args ...Value) ([]Value, error) {
	res, err := s.vm.Call(fn, args...)
	if err != nil {
		return nil, s.notifyPanic(err)
	}
	return res, nil
}

// Call1 invokes fn(args...) and returns its first result (or Nil()) with zero return-slice
// allocation on the hot Lua/GoFunc1 paths.
func (s *State) Call1(fn Value, args ...Value) (Value, error) {
	v, err := s.vm.Call1(fn, args...)
	if err != nil {
		return vm.NilValue(), s.notifyPanic(err)
	}
	return v, nil
}

// ProtectedCall invokes fn(args...) in protected mode with optional errHandler (pass Nil()
// for none, matching lua_pcall). Returns ErrYielded if fn suspends a coroutine, or a
// materialized *LuaError on caught errors.
func (s *State) ProtectedCall(fn Value, errHandler Value, args ...Value) ([]Value, error) {
	return s.vm.ProtectedCall(fn, errHandler, args...)
}

func wrapCont(k ContFunc) vm.ContFunc {
	if k == nil {
		return nil
	}
	return func(raw *vm.State, status vm.ErrorKind, args []vm.Value) ([]vm.Value, error) {
		return k(fromVM(raw), status, args)
	}
}

// CallCont invokes fn(args...) in yieldable mode with continuation k (matching lua_callk).
// If fn yields, CallCont returns (nil, ErrYielded) which the caller must return immediately.
func (s *State) CallCont(fn Value, args []Value, k ContFunc) ([]Value, error) {
	res, err := s.vm.CallCont(fn, args, wrapCont(k))
	return res, s.notifyPanic(err)
}

// PCallCont invokes fn(args...) in protected yieldable mode with optional errHandler and
// continuation k (matching lua_pcallk).
func (s *State) PCallCont(fn Value, errHandler Value, args []Value, k ContFunc) ([]Value, error) {
	return s.vm.PCallCont(fn, errHandler, args, wrapCont(k))
}

// Yield suspends the currently executing coroutine with results (matching lua_yield).
func (s *State) Yield(results ...Value) ([]Value, error) { return s.vm.Yield(results...) }

// YieldCont suspends the currently executing coroutine with results and schedules continuation k
// on resume (matching lua_yieldk).
func (s *State) YieldCont(results []Value, k ContFunc) ([]Value, error) {
	return s.vm.YieldCont(results, wrapCont(k))
}

// IsYieldable reports whether the currently executing thread can yield (matching lua_isyieldable).
func (s *State) IsYieldable() bool { return s.vm.IsYieldable() }

// ToClose marks val at 1-based slot on the active native call frame as a to-be-closed variable
// (matching lua_toclose).
func (s *State) ToClose(slot int, val Value) error { return s.notifyPanic(s.vm.ToClose(slot, val)) }

// CloseSlot closes all to-be-closed slots at or above slot on the active native call frame
// in LIFO order (matching lua_closeslot).
func (s *State) CloseSlot(slot int) error { return s.notifyPanic(s.vm.CloseSlot(slot)) }

// CloseValue directly invokes val's __close metamethod with errVal (nil/None for normal close).
func (s *State) CloseValue(val Value, errVal Value) error {
	return s.notifyPanic(s.vm.CloseValue(val, errVal))
}

// --- Go Functions & C Closure Upvalues ---

// NewFunc wraps fn as a Lua callable Value with optional captured upvalues (up to 255,
// matching lua_pushcclosure).
func (s *State) NewFunc(name string, fn GoFunc, upvals ...Value) (Value, error) {
	if fn == nil {
		return vm.NilValue(), nil
	}
	v, err := s.vm.NewNativeClosure(name, func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
		return fn(fromVM(raw), args)
	}, nil, fn, upvals...)
	return v, s.notifyPanic(err)
}

// NewFunc1 wraps a zero-allocation single-return GoFunc1 as a Lua callable Value with optional
// captured upvalues (up to 255).
func (s *State) NewFunc1(name string, fn GoFunc1, upvals ...Value) (Value, error) {
	if fn == nil {
		return vm.NilValue(), nil
	}
	v, err := s.vm.NewNativeClosure(name, nil, func(raw *vm.State, args []vm.Value) (vm.Value, error) {
		return fn(fromVM(raw), args)
	}, nil, upvals...)
	return v, s.notifyPanic(err)
}

// RegisterFunc installs a GoFunc into _G[name] (honoring _ENV metamethods).
func (s *State) RegisterFunc(name string, fn GoFunc) error {
	v, err := s.NewFunc(name, fn)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// RegisterFunc1 installs a zero-allocation single-return GoFunc1 into _G[name]
// (honoring _ENV metamethods).
func (s *State) RegisterFunc1(name string, fn GoFunc1) error {
	v, err := s.NewFunc1(name, fn)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// ClosureUpvalue reads the 1-based upvalue of the currently executing Go closure
// (matching lua_upvalueindex(idx)), returning None() if out of range.
func (s *State) ClosureUpvalue(idx int) Value { return s.vm.ClosureUpvalue(idx) }

// SetClosureUpvalue updates the 1-based upvalue of the currently executing Go closure
// with GC write barrier, returning false if out of range.
func (s *State) SetClosureUpvalue(idx int, val Value) bool {
	return s.vm.SetClosureUpvalue(idx, val)
}

// --- Globals & Metamethod Indexing ---

// GetGlobal reads _G[name] honoring _ENV __index metamethods (matching lua_getglobal).
func (s *State) GetGlobal(name string) (Value, error) {
	v, err := s.vm.GetGlobalMM(name)
	return v, s.notifyPanic(err)
}

// SetGlobal assigns _G[name] = val honoring _ENV __newindex metamethods (matching lua_setglobal).
func (s *State) SetGlobal(name string, val Value) error {
	return s.notifyPanic(s.vm.SetGlobalMM(name, val))
}

// Index reads target[key] honoring __index metamethods (matching lua_gettable).
func (s *State) Index(target, key Value) (Value, error) {
	v, err := s.vm.Index(target, key)
	return v, s.notifyPanic(err)
}

// SetIndex assigns target[key] = val honoring __newindex metamethods (matching lua_settable).
func (s *State) SetIndex(target, key, val Value) error {
	return s.notifyPanic(s.vm.SetIndex(target, key, val))
}

// Field reads target[key] honoring __index metamethods (matching lua_getfield).
func (s *State) Field(target Value, key string) (Value, error) {
	v, err := s.vm.Field(target, key)
	return v, s.notifyPanic(err)
}

// SetField assigns target[key] = val honoring __newindex metamethods (matching lua_setfield).
func (s *State) SetField(target Value, key string, val Value) error {
	return s.notifyPanic(s.vm.SetField(target, key, val))
}

// IndexInt reads target[idx] honoring __index metamethods (matching lua_geti).
func (s *State) IndexInt(target Value, idx int64) (Value, error) {
	v, err := s.vm.IndexInt(target, idx)
	return v, s.notifyPanic(err)
}

// SetIndexInt assigns target[idx] = val honoring __newindex metamethods (matching lua_seti).
func (s *State) SetIndexInt(target Value, idx int64, val Value) error {
	return s.notifyPanic(s.vm.SetIndexInt(target, idx, val))
}

// --- Host GC-Root Handle ---

// Handle is a value-type GC-anchored host reference to a Lua Value.
// While pinned, MoeLua's per-State Lua GC treats the referenced value as a live root.
type Handle struct {
	s   *State
	id  int
	val Value
}

// Pin anchors v as a live GC root in s until Release is called (zero heap allocation).
func (s *State) Pin(v Value) Handle {
	return Handle{
		s:   s,
		id:  s.vm.Ref(v),
		val: v,
	}
}

// Value returns the anchored Lua Value (or Nil() if zero or closed).
func (h Handle) Value() Value {
	if h.id == 0 || h.s == nil || h.s.vm.IsClosed() {
		return vm.NilValue()
	}
	return h.val
}

// Release unpins the reference so the Lua value may be collected when otherwise unreachable.
// Safe and idempotent to call multiple times.
func (h *Handle) Release() {
	if h == nil || h.id == 0 {
		return
	}
	if h.s != nil && !h.s.vm.IsClosed() {
		h.s.vm.Unref(h.id)
	}
	h.id = 0
	h.val = vm.NilValue()
}
