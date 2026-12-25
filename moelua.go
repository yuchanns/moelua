package moelua

import (
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/vm"
)

// ErrStateClosed is returned when operations are attempted on a nil or closed State/Table.
var ErrStateClosed = vm.ErrStateClosed

// ErrHookYield may be returned from a HostHookFunc during a HookLine or HookCount
// event on a yieldable coroutine to suspend execution with zero yielded values
// (matching PUC-Rio Lua 5.5.1 lua_yield(L, 0) / CIST_HOOKYIELD inside a C hook).
var ErrHookYield = vm.ErrHookYield

// ErrGCStopped is returned when GC control is invoked while the collector is internally
// stopped (during GC work, a __gc finalizer, or State.Close teardown), matching PUC-Rio
// lua_gc returning -1 under GCSTPGC | GCSTPCLS.
var ErrGCStopped = vm.ErrGCStopped

// ErrMemoryResourceBusy is returned when replacing a State's MemoryResource is attempted
// from inside a MemoryResource callback, during active GC mark/sweep or emergency GC, or
// during State.Close teardown.
var ErrMemoryResourceBusy = vm.ErrMemoryResourceBusy

// MemoryResource supplies, resizes, and reclaims 8-byte-aligned backing byte blocks for a
// State's noscan Arena (slab pages, large spans, and per-State template clones) and
// external Lua byte buffers. A nil MemoryResource uses Go's default heap allocator.
type MemoryResource = vm.MemoryResource

// GCMode selects the Lua 5.5.1 garbage collection mode (matching LUA_GCINC / LUA_GCGEN).
type GCMode = vm.GCMode

const (
	GCIncremental  GCMode = vm.GCIncremental
	GCGenerational GCMode = vm.GCGenerational
)

// GCParam identifies a Lua 5.5.1 garbage collector tuning parameter (matching LUA_GCP*).
type GCParam = vm.GCParam

const (
	GCParamMinorMul   GCParam = vm.GCParamMinorMul
	GCParamMajorMinor GCParam = vm.GCParamMajorMinor
	GCParamMinorMajor GCParam = vm.GCParamMinorMajor
	GCParamPause      GCParam = vm.GCParamPause
	GCParamStepMul    GCParam = vm.GCParamStepMul
	GCParamStepSize   GCParam = vm.GCParamStepSize
)

// HookMask selects which debug hook events are delivered to a HostHookFunc
// (matching PUC-Rio Lua 5.5.1 LUA_MASK* bits).
type HookMask = vm.HookMask

const (
	HookMaskCall  HookMask = vm.HookMaskCall
	HookMaskRet   HookMask = vm.HookMaskRet
	HookMaskLine  HookMask = vm.HookMaskLine
	HookMaskCount HookMask = vm.HookMaskCount
)

// HookEvent identifies the debug event delivered to a HostHookFunc.
type HookEvent = vm.HookEvent

const (
	HookCall     HookEvent = vm.HookCall
	HookReturn   HookEvent = vm.HookReturn
	HookLine     HookEvent = vm.HookLine
	HookCount    HookEvent = vm.HookCount
	HookTailCall HookEvent = vm.HookTailCall
)

// HostHookFunc is a Go-level debug hook installed via State.SetHostHook or Thread.SetHostHook
// (analogous to PUC-Rio lua_Hook / lua_sethook). line is the 1-based source line for HookLine
// events and -1 for other events. Returning ErrHookYield during HookLine or HookCount on a
// yieldable coroutine suspends the coroutine with zero yielded values.
type HostHookFunc func(s *State, event HookEvent, line int) error

// ValueType identifies a Lua 5.5.1 value type matching lua.h LUA_T* constants.
type ValueType = vm.ValueType

const (
	TypeNone          = vm.TypeNone
	TypeNil           = vm.TypeNil
	TypeBoolean       = vm.TypeBoolean
	TypeLightUserdata = vm.TypeLightUserdata
	TypeNumber        = vm.TypeNumber
	TypeString        = vm.TypeString
	TypeTable         = vm.TypeTable
	TypeFunction      = vm.TypeFunction
	TypeUserdata      = vm.TypeUserdata
	TypeThread        = vm.TypeThread
)

// ErrorKind classifies Lua 5.5.1 errors (matching lua.h LUA_ERR* and lauxlib.h LUA_ERRFILE).
type ErrorKind = vm.ErrorKind

const (
	ErrorRuntime ErrorKind = vm.ErrorRuntime // LUA_ERRRUN: runtime error (including call-depth overflow)
	ErrorSyntax  ErrorKind = vm.ErrorSyntax  // LUA_ERRSYNTAX: syntax, binary chunk, or load mode error
	ErrorMemory  ErrorKind = vm.ErrorMemory  // LUA_ERRMEM: memory allocation failure (bypasses message handlers)
	ErrorHandler ErrorKind = vm.ErrorHandler // LUA_ERRERR: error while running a message handler (bypasses message handlers)
	ErrorFile    ErrorKind = vm.ErrorFile    // LUA_ERRFILE: file open/read error
)

// LuaError represents a Lua 5.5.1 error carrying an arbitrary Lua Value and its ErrorKind.
// Use errors.As(err, &le) to inspect le.Value() and le.Kind(), or ErrorKindOf(err) to classify
// any Lua runtime, syntax, memory, handler, or file error.
type LuaError = vm.LuaError

// ErrorKindOf classifies err into its Lua 5.5.1 ErrorKind when applicable.
func ErrorKindOf(err error) (ErrorKind, bool) { return vm.ErrorKindOf(err) }

// ArithOp identifies a Lua 5.5.1 arithmetic or bitwise operation (matching lua.h LUA_OP*).
type ArithOp = vm.ArithOp

const (
	ArithAdd  ArithOp = vm.ArithAdd  // LUA_OPADD (+)
	ArithSub  ArithOp = vm.ArithSub  // LUA_OPSUB (-)
	ArithMul  ArithOp = vm.ArithMul  // LUA_OPMUL (*)
	ArithMod  ArithOp = vm.ArithMod  // LUA_OPMOD (%)
	ArithPow  ArithOp = vm.ArithPow  // LUA_OPPOW (^)
	ArithDiv  ArithOp = vm.ArithDiv  // LUA_OPDIV (/)
	ArithIDiv ArithOp = vm.ArithIDiv // LUA_OPIDIV (//)
	ArithBAnd ArithOp = vm.ArithBAnd // LUA_OPBAND (&)
	ArithBOr  ArithOp = vm.ArithBOr  // LUA_OPBOR (|)
	ArithBXor ArithOp = vm.ArithBXor // LUA_OPBXOR (~)
	ArithShl  ArithOp = vm.ArithShl  // LUA_OPSHL (<<)
	ArithShr  ArithOp = vm.ArithShr  // LUA_OPSHR (>>)
	ArithUnm  ArithOp = vm.ArithUnm  // LUA_OPUNM (unary -)
	ArithBNot ArithOp = vm.ArithBNot // LUA_OPBNOT (unary ~)
)

// CompareOp identifies a Lua 5.5.1 comparison operation (matching lua.h LUA_OP*).
type CompareOp = vm.CompareOp

const (
	CompareEQ CompareOp = vm.CompareEQ // LUA_OPEQ (==)
	CompareLT CompareOp = vm.CompareLT // LUA_OPLT (<)
	CompareLE CompareOp = vm.CompareLE // LUA_OPLE (<=)
)

// MessageHandler transforms a Lua error value while the failing call stack is still live
// (analogous to PUC-Rio lua_pcall's C message handler). Return the replacement Lua Value
// (Nil normalizes to "<no error object>"), or return a non-nil error to raise inside error
// handling (re-entering up to the C-call handler limit -> ErrorHandler).
type MessageHandler func(s *State, err Value) (Value, error)

// State is a single-goroutine Lua 5.5.1 execution environment.
// Call Close when finished to flush open files and run remaining __gc finalizers in LIFO order.
type State struct {
	vm *vm.State
}

func (s *State) ready() bool {
	return s != nil && s.vm != nil
}

// LibMask selects which Lua 5.5.1 standard libraries are opened in a State or Template,
// mirroring PUC-Rio Lua 5.5's luaL_openselectedlibs bitmask plus a sandboxed package option.
type LibMask = vm.LibMask

const (
	// LibNone opens no standard libraries (an empty global environment).
	LibNone = vm.LibNone
	// LibBase opens core globals (_G, _VERSION, print, assert, error, pcall, xpcall, type,
	// tostring, tonumber, select, raw*, set/getmetatable, collectgarbage, next, pairs,
	// ipairs, warn, load) without filesystem loaders.
	LibBase = vm.LibBase
	// LibBaseFile opens filesystem script loaders in base (loadfile, dofile).
	LibBaseFile = vm.LibBaseFile
	// LibPackage opens the full package library and require() (including OS filesystem searchers).
	LibPackage = vm.LibPackage
	// LibPackageSafe opens a sandboxed package library and require() using ONLY in-memory
	// package.preload plus host-registered WithFS / AddSearcher searchers (no OS disk access,
	// no package.loadlib, no package.searchpath, ignores LUA_PATH/LUA_CPATH).
	LibPackageSafe = vm.LibPackageSafe
	// LibCoroutine opens the coroutine library.
	LibCoroutine = vm.LibCoroutine
	// LibString opens the string library and string type metatable.
	LibString = vm.LibString
	// LibUTF8 opens the utf8 library.
	LibUTF8 = vm.LibUTF8
	// LibTable opens the table library.
	LibTable = vm.LibTable
	// LibMath opens the math library.
	LibMath = vm.LibMath
	// LibIO opens the io library and binds stdin/stdout/stderr handles.
	LibIO = vm.LibIO
	// LibOS opens the os library.
	LibOS = vm.LibOS
	// LibDebug opens the debug library.
	LibDebug = vm.LibDebug

	// LibAll opens the complete Lua 5.5.1 standard library (default for New).
	LibAll = vm.LibAll
	// LibSafe opens the compute-safe sandbox subset (base without loadfile/dofile,
	// coroutine, string, utf8, table, math). Combine with LibPackageSafe to also enable
	// sandboxed require() over Preload and WithFS.
	LibSafe = vm.LibSafe
)

type preloadSpec struct {
	name   string
	loader GoFunc
}

// Option configures a newly created State or Template.
type Option func(*stateConfig)

type stateConfig struct {
	out         io.Writer
	errOut      io.Writer
	memLimit    int64
	memRes      MemoryResource
	fsList      []fs.FS
	preloads    []preloadSpec
	hasLibs     bool
	libs        LibMask
	preloadLibs LibMask
	noEnv       bool
	jit         bool
}

// WithOutput redirects Lua print() output to w.
func WithOutput(w io.Writer) Option {
	return func(c *stateConfig) { c.out = w }
}

// WithErrorOutput redirects Lua warn() output to w.
func WithErrorOutput(w io.Writer) Option {
	return func(c *stateConfig) { c.errOut = w }
}

// WithMemoryLimit sets a per-State VM-accounted memory cap in bytes (<= 0 disables the cap).
// It applies from State or Template construction and option configuration onward (excluding
// shared immutable Template data when cloning via Template.NewState), tracking Lua tables,
// strings, closures, threads, and stack growth and triggering at most one emergency GC recount
// (without running __gc finalizers mid-allocation) before raising a recoverable Lua
// "not enough memory" error. It is a soft VM-level resource guard rather than an OS RSS cgroup.
func WithMemoryLimit(bytes int64) Option {
	return func(c *stateConfig) { c.memLimit = bytes }
}

// WithMemoryResource configures a custom per-State MemoryResource supplying backing byte
// blocks for the State's noscan Arena and external Lua byte buffers (nil uses Go's default
// heap allocator). When passed to NewTemplate, the resource is used during template
// bootstrap/setup and all its blocks are released before NewTemplate returns so the
// resulting Template holds zero references to the caller's resource. When passed to
// Template.NewState, shared immutable Template data is excluded and only per-State clone
// and runtime blocks are allocated from res.
func WithMemoryResource(res MemoryResource) Option {
	return func(c *stateConfig) { c.memRes = res }
}

// WithFS registers an io/fs.FS (such as embed.FS or os.DirFS) as a Lua require() module searcher
// right after package.preload and before OS filesystem searchers. Multiple WithFS options are
// searched in registration order. Requires LibPackage or LibPackageSafe to be enabled.
func WithFS(fsys fs.FS) Option {
	return func(c *stateConfig) {
		c.fsList = append(c.fsList, fsys)
	}
}

// WithNoEnv ignores LUA_PATH/LUA_CPATH environment variables (equivalent to lua -E).
func WithNoEnv() Option {
	return func(c *stateConfig) { c.noEnv = true }
}

// WithLibs selects which Lua 5.5.1 standard libraries are opened in the State or Template
// (defaults to LibAll when omitted). Combine library flags with bitwise OR, e.g.
// WithLibs(LibSafe | LibPackageSafe) for a sandbox with require() over Preload/WithFS.
func WithLibs(mask LibMask) Option {
	return func(c *stateConfig) {
		c.hasLibs = true
		c.libs = mask
	}
}

// WithPreloadLibs registers lazy loaders for the selected Lua 5.5.1 standard libraries into
// package.preload without populating globals, mirroring the preload bitmask of PUC-Rio Lua 5.5's
// luaL_openselectedlibs(L, load, preload). Libraries already opened via WithLibs are skipped,
// and explicit WithPreload entries override WithPreloadLibs for the same module name.
func WithPreloadLibs(mask LibMask) Option {
	return func(c *stateConfig) {
		c.preloadLibs |= mask
	}
}

// WithPreload registers a Go module loader into package.preload[name] on the created
// State or Template so Lua require(name) loads it lazily. May be passed multiple times.
func WithPreload(name string, loader GoFunc) Option {
	return func(c *stateConfig) {
		c.preloads = append(c.preloads, preloadSpec{name: name, loader: loader})
	}
}

// WithJIT opts this State into the optional native JIT execution tier on supported
// platforms (arm64/amd64 on macOS, Linux, and Windows). When omitted, States run strictly
// on the default noJIT interpreter with zero JIT memory or dispatch overhead. On
// unsupported platforms, -tags moeluanojit builds, or OS sandboxes that deny PROT_EXEC,
// WithJIT gracefully falls back to the interpreter.
func WithJIT() Option {
	return func(c *stateConfig) { c.jit = true }
}

// JITSupported reports whether the current build/platform supports the optional JIT tier.
func JITSupported() bool {
	return vm.JITSupported()
}

func newNativeGoFunc(name string, fn GoFunc) *vm.NativeFunc {
	return &vm.NativeFunc{
		Name:        name,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			return fn(wrapVMState(raw), args)
		},
	}
}

func bindState(raw *vm.State, st *State) {
	raw.SetHost(st)
	raw.BindOwner(arena.RootOwnerToken{}, st, &st.vm)
}

func wrapVMState(raw *vm.State) *State {
	if st, ok := raw.Owner().(*State); ok {
		return st
	}
	st := &State{vm: raw}
	raw.BindOwner(arena.RootOwnerToken{}, st, &st.vm)
	return st
}

func applyStateConfig(st *State, cfg *stateConfig) error {
	raw := st.vm
	if cfg.out != nil {
		raw.SetOutput(cfg.out)
	}
	if cfg.errOut != nil {
		raw.SetErrOutput(cfg.errOut)
	}
	for _, fsys := range cfg.fsList {
		if err := st.AddFS(fsys); err != nil {
			return err
		}
	}
	if cfg.preloadLibs != 0 {
		if err := raw.PreloadLibs(cfg.preloadLibs); err != nil {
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
	return nil
}

// New creates a new Lua 5.5.1 State cloned rapidly from a compacted stdlib template.
// By default all standard libraries (LibAll) are opened; pass WithLibs to select a subset.
// Any WithMemoryLimit cap is enforced across per-State clone allocations and option setup;
// on failure any partially initialized State is closed before returning the error.
func New(opts ...Option) (*State, error) {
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
	raw, err := vm.NewStateWithLibs(mask, cfg.noEnv, cfg.memLimit, cfg.memRes)
	if err != nil {
		return nil, err
	}
	st := &State{vm: raw}
	bindState(raw, st)
	if err := applyStateConfig(st, &cfg); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// Template is an immutable, compacted Arena snapshot of a preconfigured Lua 5.5.1 environment
// (selected standard libraries plus custom host modules, globals, metatables, or Lua helpers).
// Multiple goroutines may call (*Template).NewState concurrently to spawn isolated States in
// microseconds without repeating library registration.
type Template struct {
	raw *vm.Template
}

// NewTemplate builds a reusable Template snapshot by opening the selected standard libraries
// (default LibAll; override with WithLibs), applying any WithFS / WithPreload options, and
// invoking setup (if non-nil) once to register custom host libraries or Lua helpers.
// Any WithMemoryLimit cap is enforced throughout bootstrap, option configuration, and setup;
// on failure all partial bootstrap allocations and open handles are cleaned up.
//
// Callbacks registered via RegisterFunc, RegisterFunc1, Preload, RequireLib, NewFunc,
// NewFunc1, or AddSearcher dynamically resolve the active cloned *State at call time so a
// single Template can safely back concurrent independent States. Setup must not leave open
// OS file handles, unreleased Pin handles, or active debug hooks. The setup *State handle is
// invalidated when NewTemplate returns.
//
// GC & Clone Liveness in Setup Callbacks: Lua strings (like tables, closures, userdata, and
// coroutines) are GC-managed objects, and Go closure variables captured during setup do not
// act as Lua GC roots and are shared across clones. Do not capture builder-State Values
// (including Lua string Values) in Go closures; instead bind per-clone rooted Values as Lua
// upvalues via NewFunc/NewFunc1/RegisterFunc/RegisterFunc1, read rooted values from the
// active cloned cur *State (e.g. globals, tables, or cur.Upvalue(n)), or capture Go strings
// and materialize them on demand with cur.NewString.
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
	rawTmpl, err := vm.BuildTemplate(mask, cfg.memLimit, cfg.memRes, func(raw *vm.State) error {
		st := &State{vm: raw}
		bindState(raw, st)
		if cfg.noEnv {
			if err := raw.SetNoEnv(); err != nil {
				return err
			}
		} else if setup != nil {
			if err := raw.ApplyPackageEnv(); err != nil {
				return err
			}
		}
		if err := applyStateConfig(st, &cfg); err != nil {
			return err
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
// Per-State runtime options (WithJIT, WithMemoryLimit, WithOutput, WithErrorOutput,
// WithNoEnv, WithFS, WithPreloadLibs, WithPreload, and optional additional WithLibs) are
// applied to the newly cloned State. WithMemoryLimit counts per-State private clone
// allocations and option setup while excluding shared frozen Template data. On failure any
// partially initialized State is closed before returning the error. Safe to call concurrently.
func (t *Template) NewState(opts ...Option) (*State, error) {
	if t == nil || t.raw == nil {
		return nil, fmt.Errorf("moelua: nil template")
	}
	var cfg stateConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	raw, err := t.raw.Clone(cfg.noEnv, cfg.memLimit, cfg.memRes)
	if err != nil {
		return nil, err
	}
	st := &State{vm: raw}
	bindState(raw, st)
	if cfg.hasLibs {
		if err := raw.OpenLibs(cfg.libs); err != nil {
			st.Close()
			return nil, err
		}
	}
	if err := applyStateConfig(st, &cfg); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// JITEnabled reports whether the optional native JIT tier is active on this State.
func (s *State) JITEnabled() bool {
	if !s.ready() {
		return false
	}
	return s.vm.JITEnabled()
}

// Raw returns the underlying *vm.State for advanced low-level integration (nil if closed).
func (s *State) Raw() *vm.State {
	if !s.ready() {
		return nil
	}
	return s.vm
}

// Close runs all remaining __gc finalizers in strict LIFO order and flushes/closes
// all open non-standard Lua file handles. Calling Close multiple times or on a nil
// State is safe and idempotent.
func (s *State) Close() {
	if !s.ready() {
		return
	}
	raw := s.vm
	raw.Close()
	if raw.IsClosed() {
		s.vm = nil
	}
}

// SetOutput redirects print() output.
func (s *State) SetOutput(w io.Writer) {
	if s.ready() {
		s.vm.SetOutput(w)
	}
}

// SetErrorOutput redirects warn() output.
func (s *State) SetErrorOutput(w io.Writer) {
	if s.ready() {
		s.vm.SetErrOutput(w)
	}
}

// SetMemoryLimit sets or updates the per-State hard memory cap in bytes (<= 0 disables).
// Enforcement checks MemoryStats.Budget() (Live + Metadata + Reserved + Temporary);
// lowering the cap below current MemoryUsage() takes effect on subsequent allocations
// without immediately failing or forcing a collection.
func (s *State) SetMemoryLimit(bytes int64) {
	if s.ready() {
		s.vm.SetMemoryLimit(bytes)
	}
}

// MemoryLimit returns the configured per-State memory cap in bytes (0 if unlimited or closed).
func (s *State) MemoryLimit() int64 {
	if !s.ready() {
		return 0
	}
	return s.vm.MemoryLimit()
}

// MemoryStats reports a State's O(1) incremental memory accounting breakdown.
type MemoryStats = vm.MemoryStats

// MemoryUsage returns the current VM-accounted occupied memory in bytes
// (Live + Metadata + Temporary = MemoryStats.Used(), excluding unmaterialized Reserved bytes).
// Compare with GCCount / collectgarbage("count"), which report LuaBytes (Live + Temporary)
// without internal Arena/VM metadata, and MemoryLimit, which bounds MemoryStats.Budget().
func (s *State) MemoryUsage() int64 {
	if !s.ready() {
		return 0
	}
	return s.vm.MemoryUsage()
}

// MemoryStats returns the O(1) four-category memory accounting breakdown for this State.
func (s *State) MemoryStats() MemoryStats {
	if !s.ready() {
		return MemoryStats{}
	}
	return s.vm.MemoryStats()
}

// MemoryResource returns the State's currently active MemoryResource (nil for Go's default
// heap allocator or a closed State).
func (s *State) MemoryResource() MemoryResource {
	if !s.ready() {
		return nil
	}
	return s.vm.MemoryResource()
}

// SetMemoryResource replaces the State's active MemoryResource and returns the previous one.
// Passing nil restores Go's default heap allocator. Existing live blocks stay valid and are
// released back to their original owning MemoryResource on free, cross-resource realloc, or
// State.Close; all subsequent allocations route to res.
//
// Replacement is rejected with ErrStateClosed on a closed State, or ErrMemoryResourceBusy
// while executing inside a MemoryResource callback, during active GC mark/sweep or
// emergency GC, or during State.Close teardown. Replacement is permitted during normal Go
// callbacks and normal (non-closing) __gc finalizers.
func (s *State) SetMemoryResource(res MemoryResource) (MemoryResource, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.SetMemoryResource(res)
}

// AddFS registers an io/fs.FS module searcher into package.searchers.
func (s *State) AddFS(fsys fs.FS) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.AddFS(fsys)
}

// AddSearcher appends a custom Go searcher function to package.searchers.
func (s *State) AddSearcher(name string, fn GoFunc) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if fn == nil {
		return fmt.Errorf("moelua: AddSearcher %q requires a non-nil searcher", name)
	}
	return s.vm.AddSearcher(newNativeGoFunc(name, fn))
}

// Preload registers a Go module loader into package.preload[name] so Lua require(name)
// invokes loader lazily and caches its result in package.loaded[name].
// Passing a nil loader removes any existing preload entry for name.
func (s *State) Preload(name string, loader GoFunc) error {
	if !s.ready() {
		return ErrStateClosed
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	v := vm.NilValue()
	var ls *vm.LuaString
	if loader != nil {
		var err error
		ls, err = s.vm.InternKey(name)
		if err != nil {
			return err
		}
		// Root the interned name across the loader allocation (emergency GC recount).
		if err := s.vm.PinTemp(vm.StringValue(ls)); err != nil {
			return err
		}
		v, err = s.NewFunc(name, loader)
		if err != nil {
			return err
		}
		// Root the newly created loader across PreloadTable().RawSetStr (emergency GC recount).
		if err := s.vm.PinTemp(v); err != nil {
			return err
		}
	} else {
		var ok bool
		ls, ok = s.vm.LookupString(name)
		if !ok {
			return nil
		}
		if err := s.vm.PinTemp(vm.StringValue(ls)); err != nil {
			return err
		}
	}
	pt := s.vm.PreloadTable()
	if err := s.vm.ConsumeMemErr(); err != nil {
		return err
	}
	if pt == nil {
		return fmt.Errorf("moelua: registry unavailable")
	}
	pt.RawSetStr(s.vm, ls, v)
	return s.vm.ConsumeMemErr()
}

// OpenLibs opens the selected Lua 5.5.1 standard libraries on s (idempotent per library).
// Mirrors the load bitmask of PUC-Rio Lua 5.5's luaL_openselectedlibs.
func (s *State) OpenLibs(mask LibMask) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.OpenLibs(mask)
}

// PreloadLibs registers lazy loaders for the selected Lua 5.5.1 standard libraries into
// package.preload without populating globals, mirroring the preload bitmask of PUC-Rio Lua 5.5's
// luaL_openselectedlibs(L, load, preload). Libraries already opened on s are skipped.
func (s *State) PreloadLibs(mask LibMask) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.PreloadLibs(mask)
}

// RequireLib mirrors PUC-Rio Lua 5.5's luaL_requiref: if package.loaded[name] is absent or
// falsy, invokes loader(s, [String(name)]), caches the returned module (defaulting to true
// if nil/false) in package.loaded[name], and optionally sets global _G[name] when global is true.
func (s *State) RequireLib(name string, loader GoFunc, global bool) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if loader == nil {
		return vm.NilValue(), fmt.Errorf("moelua: RequireLib %q requires a non-nil loader", name)
	}
	return s.vm.RequireLib(name, newNativeGoFunc(name, loader), global)
}

// CollectGarbage executes a full deterministic Lua 5.5 GC cycle (including weak-table
// clearing and synchronous __gc finalizers), matching lua_gc(LUA_GCCOLLECT).
// Returns ErrStateClosed if s is closed, or ErrGCStopped if called while internally stopped.
func (s *State) CollectGarbage() error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.CollectFull()
}

// StopGC pauses automatic garbage collection steps (matching lua_gc(LUA_GCSTOP)).
// Returns ErrStateClosed if s is closed, or ErrGCStopped if called while internally stopped.
func (s *State) StopGC() error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.StopGC()
}

// RestartGC resumes automatic garbage collection steps and resets pacing debt to 0
// (matching lua_gc(LUA_GCRESTART)). Returns ErrStateClosed if s is closed, or ErrGCStopped
// if called while internally stopped.
func (s *State) RestartGC() error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.RestartGC()
}

// GCIsRunning reports whether automatic garbage collection is running (matching lua_gc(LUA_GCISRUNNING)).
// Returns ErrStateClosed if s is closed, or ErrGCStopped if called while internally stopped.
func (s *State) GCIsRunning() (bool, error) {
	if !s.ready() {
		return false, ErrStateClosed
	}
	return s.vm.GCIsRunning()
}

// StepGC performs an explicit garbage collection step (matching lua_gc(LUA_GCSTEP)):
// stepBytes <= 0 forces one basic step immediately; stepBytes > 0 advances debt by stepBytes
// and runs one basic step only when debt reaches the pacing threshold.
// Returns true iff GC work ran and completed a collection cycle, preserving stopped/running state.
func (s *State) StepGC(stepBytes int64) (bool, error) {
	if !s.ready() {
		return false, ErrStateClosed
	}
	return s.vm.StepGC(stepBytes)
}

// GCMode returns the State's active public GC mode (GCIncremental or GCGenerational).
// Returns GCIncremental if s is closed.
func (s *State) GCMode() GCMode {
	if !s.ready() {
		return GCIncremental
	}
	return s.vm.GCMode()
}

// SetGCMode switches the State's GC mode (matching lua_gc(LUA_GCINC/LUA_GCGEN)) and returns
// the previous mode. Returns ErrStateClosed if s is closed, ErrGCStopped if internally stopped,
// or an error if mode is invalid.
func (s *State) SetGCMode(mode GCMode) (GCMode, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.SetGCMode(mode)
}

// GCParam returns the current decoded value of GC parameter param (matching lua_gc(LUA_GCPARAM) query).
func (s *State) GCParam(param GCParam) (int, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.GCParam(param)
}

// SetGCParam updates GC parameter param to value (encoded via Lua 5.5 luaO_codeparam) and
// returns the previous decoded value (matching lua_gc(LUA_GCPARAM) update).
func (s *State) SetGCParam(param GCParam, value int) (int, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.SetGCParam(param, value)
}

// GCCount returns Lua-visible GC-tracked allocated bytes (Live + GC-tracked Temporary,
// excluding internal Arena/VM metadata and external luaL_Buffer scratch boxes allocated
// directly against the host budget), matching PUC-Rio lua_gc(LUA_GCCOUNT/LUA_GCCOUNTB)
// and collectgarbage("count") * 1024. Returns ErrStateClosed if s is closed, or
// ErrGCStopped if called while internally stopped.
func (s *State) GCCount() (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.GCCount()
}

// Chunk is an immutable, verified Lua 5.5.1 compiled bytecode prototype.
// A single *Chunk may be loaded into any number of independent States concurrently.
type Chunk struct {
	proto *bytecode.Proto
}

// Compile compiles Lua 5.5.1 source text into a verified immutable *Chunk
// using the zero-copy string fast path.
func Compile(name, src string) (*Chunk, error) {
	p, err := compiler.Compile(name, src)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// CompileReader streams Lua 5.5.1 source text from r into a verified immutable *Chunk
// without reading the entire input into memory first.
func CompileReader(name string, r io.Reader) (*Chunk, error) {
	p, err := compiler.CompileReader(name, r)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// LoadChunk decodes and verifies a PUC-Rio Lua 5.5.1 binary chunk using the slice fast path.
// Binary chunks are trusted input; verification provides panic-freedom defense in depth.
func LoadChunk(binary []byte) (*Chunk, error) {
	p, err := bytecode.Undump(binary)
	if err != nil {
		return nil, vm.WrapSyntaxError(err)
	}
	return &Chunk{proto: p}, nil
}

// LoadChunkReader streams and verifies a PUC-Rio Lua 5.5.1 binary chunk from r without
// materializing the full input buffer first.
func LoadChunkReader(r io.Reader) (*Chunk, error) {
	p, err := vm.UndumpReader(r)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// Dump serializes the chunk into PUC-Rio Lua 5.5.1 binary bytecode format.
// If strip is true, debug info (source name, line numbers, locals, upvalue names) is omitted.
func (c *Chunk) Dump(strip bool) ([]byte, error) {
	if c == nil || c.proto == nil {
		return nil, fmt.Errorf("moelua: nil chunk")
	}
	return bytecode.Dump(c.proto, strip)
}

// DumpTo streams the chunk in PUC-Rio Lua 5.5.1 binary bytecode format directly to w
// without allocating a full-size intermediate buffer.
func (c *Chunk) DumpTo(w io.Writer, strip bool) error {
	if c == nil || c.proto == nil {
		return fmt.Errorf("moelua: nil chunk")
	}
	return bytecode.DumpTo(w, c.proto, strip)
}

// Proto returns the underlying *bytecode.Proto for read-only inspection.
// Callers must not mutate the returned prototype while any State may load or run it.
func (c *Chunk) Proto() *bytecode.Proto {
	if c == nil {
		return nil
	}
	return c.proto
}

// Value is a tagged Lua 5.5 value.
//
// GC Anchoring Rule: Lua strings (other than immutable template-frozen strings) are GC-managed
// objects subject to the same liveness rules as tables, closures, userdata, and coroutines.
// Go variables—including variables captured by Go closures—holding a Value are invisible to
// MoeLua's per-State Lua GC tracer and do not constitute Lua GC roots. To keep a Lua Value
// alive across Lua execution or CollectGarbage(), bind it as a Lua upvalue via
// NewFunc/NewFunc1/RegisterFunc/RegisterFunc1, store it in Lua globals/tables/registry, or
// anchor it with (*State).Pin(v) (or (*State).PinAll(vals...) when anchoring multiple unpinned
// values together under SetMemoryLimit) and call (*Handle).Release() when done.
type Value = vm.Value

// Nil returns the Lua nil value.
func Nil() Value { return vm.NilValue() }

// Bool returns a Lua boolean value.
func Bool(b bool) Value { return vm.BoolValue(b) }

// Int returns a Lua 64-bit integer value.
func Int(i int64) Value { return vm.IntValue(i) }

// Float returns a Lua 64-bit floating-point value.
func Float(f float64) Value { return vm.FloatValue(f) }

// LightUserdata returns a non-owning light userdata Value identified by an opaque uint64
// token (analogous to PUC-Rio lua_pushlightuserdata). Light userdata values compare equal
// by token, are never collected by Lua's GC, share the LUA_TLIGHTUSERDATA type metatable,
// and do not carry Go heap pointers or user values.
func LightUserdata(token uint64) Value { return vm.LightUD(token) }

// NewString interns or wraps a Go string as a Lua string Value owned by s after checking
// and accounting for newly allocated string storage against the State's memory limit.
func (s *State) NewString(str string) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	ls, err := s.vm.InternKey(str)
	if err != nil {
		return vm.NilValue(), err
	}
	v := vm.StringValue(ls)
	if err := s.vm.GCCheckHostVal(v); err != nil {
		return vm.NilValue(), err
	}
	return v, nil
}

// NewExternalString creates a zero-copy Lua 5.5 external string backed directly by data
// (analogous to PUC-Rio lua_pushexternalstring). The caller must keep data immutable while
// the Lua string remains live.
//
// If release is non-nil, MoeLua takes ownership of data and guarantees release(data) is
// invoked exactly once:
//   - immediately before returning on creation failure (ErrStateClosed, oversized data,
//     or out-of-memory);
//   - once creation succeeds (including if the subsequent luaC_checkGC step unwinds because
//     a finalizer closes the running coroutine), ownership has transferred to s and
//     release(data) runs on GC sweep, State.Close, or NewTemplate finalization.
//
// If release is nil, data is treated as an unowned fixed external buffer that must outlive
// the Lua string (analogous to lua_pushexternalstring with falloc == NULL).
//
// Memory accounting bills only the Lua string header and Go handle metadata (not len(data)),
// matching PUC-Rio Lua 5.5.1.
func (s *State) NewExternalString(data []byte, release func([]byte)) (Value, error) {
	if !s.ready() {
		if release != nil {
			release(data)
		}
		return vm.NilValue(), ErrStateClosed
	}
	ls, err := s.vm.NewExternalString(data, release)
	if err != nil {
		return vm.NilValue(), err
	}
	v := vm.StringValue(ls)
	if err := s.vm.GCCheckHostVal(v); err != nil {
		return vm.NilValue(), err
	}
	return v, nil
}

// NewUserdata creates a full Lua userdata carrying arbitrary Go data with zero Lua user
// values after checking and accounting for its wrapper storage against the State's memory limit.
func (s *State) NewUserdata(data any) (Value, error) {
	return s.NewUserdataUV(data, 0)
}

// NewUserdataUV creates a full Lua userdata carrying arbitrary Go data and nUValues Lua
// user value slots (initialized to nil), analogous to PUC-Rio lua_newuserdatauv.
// Returns an error if s is closed, nUValues is outside PUC-Rio's valid range [0, 32766]
// (0 <= nuvalue < SHRT_MAX), or allocation exceeds the State's memory limit or MemoryResource.
func (s *State) NewUserdataUV(data any, nUValues int) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	u, err := s.vm.NewUserdata(data, nUValues)
	if err != nil {
		return vm.NilValue(), err
	}
	if err := s.vm.GCCheckHostVal(u); err != nil {
		return vm.NilValue(), err
	}
	return u, nil
}

// UserdataData returns the Go host payload stored on full host userdata v if v is a
// host-created full userdata in s and its payload is assignable to T (analogous to
// PUC-Rio lua_touserdata without requiring a named metatable). When T is any, a valid
// host userdata whose Go payload is nil returns (nil, true), distinguishing nil payload
// from non-userdata values (including light userdata), VM-internal userdata (such as
// io file handles or string.gmatch state), or a closed State.
func (s *State) UserdataData[T any](v Value) (T, bool) {
	var zero T
	if !s.ready() {
		return zero, false
	}
	return s.vm.UserdataData[T](s.vm.AsUserdata(v))
}

// SetUserdataData replaces the Go host payload stored on full host userdata v.
// Passing nil clears the payload and releases its GoRefs slot immediately.
// Returns ErrStateClosed if s is closed, an error if v is not a full userdata or is a
// VM-internal userdata, or a memory error if transitioning nil->non-nil exceeds limits.
func (s *State) SetUserdataData(v Value, data any) error {
	if !s.ready() {
		return ErrStateClosed
	}
	u := s.vm.AsUserdata(v)
	if u == nil {
		return fmt.Errorf("moelua: full userdata expected, got %s", s.vm.ObjTypeName(v))
	}
	return s.vm.SetUserdataData(u, data)
}

// GetUserValue returns the 1-based n-th Lua user value associated with full userdata v
// and true (analogous to PUC-Rio lua_getiuservalue), or (Nil(), false) if s is closed,
// v is not a full userdata, or n is outside [1, nUValues]. A valid slot holding nil
// returns (Nil(), true).
func (s *State) GetUserValue(v Value, n int) (Value, bool) {
	if !s.ready() || n < 1 {
		return vm.NilValue(), false
	}
	return s.vm.UserdataUValue(s.vm.AsUserdata(v), n-1)
}

// SetUserValue stores val in the 1-based n-th Lua user value slot of full userdata v
// with Lua 5.5.1's backward GC write barrier (analogous to PUC-Rio lua_setiuservalue).
// Returns false if s is closed, v is not a full userdata, or n is outside [1, nUValues].
func (s *State) SetUserValue(v Value, n int, val Value) bool {
	if !s.ready() || n < 1 {
		return false
	}
	return s.vm.SetUserdataUValue(s.vm.AsUserdata(v), n-1, val)
}

// NewUserdataWithMeta creates a full Lua userdata carrying arbitrary Go data and
// attaches mt as its metatable (registering __gc finalization if present on mt).
func (s *State) NewUserdataWithMeta(data any, mt *Table) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	if mt != nil {
		if !mt.ready() {
			return vm.NilValue(), ErrStateClosed
		}
		if mt.state != s {
			return vm.NilValue(), fmt.Errorf("moelua: metatable belongs to another State")
		}
		if err := s.vm.PinTemp(vm.TableValue(mt.raw)); err != nil {
			return vm.NilValue(), err
		}
	}
	u, err := s.NewUserdata(data)
	if err != nil {
		return vm.NilValue(), err
	}
	if mt != nil {
		if err := s.vm.PinTemp(u); err != nil {
			return vm.NilValue(), err
		}
		s.vm.SetMetatableOf(u, mt.raw)
		if err := s.vm.ConsumeMemErr(); err != nil {
			return vm.NilValue(), err
		}
	}
	return u, nil
}

// GetMetatable returns the metatable of v (table, userdata, string, or type metatable), or nil.
func (s *State) GetMetatable(v Value) *Table {
	if !s.ready() {
		return nil
	}
	mt := s.vm.GetMetatableOf(v)
	if mt == nil {
		return nil
	}
	return &Table{state: s, raw: mt}
}

// SetMetatable sets the metatable of v (table, userdata, string, or type metatable).
// Passing a nil mt clears the metatable.
func (s *State) SetMetatable(v Value, mt *Table) error {
	if !s.ready() {
		return ErrStateClosed
	}
	var rawMT *vm.Table
	if mt != nil {
		if !mt.ready() {
			return ErrStateClosed
		}
		if mt.state != s {
			return fmt.Errorf("moelua: metatable belongs to another State")
		}
		rawMT = mt.raw
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	if rawMT != nil {
		if err := s.vm.PinTemp(v, vm.TableValue(rawMT)); err != nil {
			return err
		}
	} else if err := s.vm.PinTemp(v); err != nil {
		return err
	}
	s.vm.SetMetatableOf(v, rawMT)
	return s.vm.ConsumeMemErr()
}

// NewMetatable creates and registers a named metatable in the Lua registry (analogous to
// luaL_newmetatable). If a table is already registered under name, it returns (existing, false, nil);
// otherwise it allocates a new table with __name = name, stores it in the registry, and returns
// (mt, true, nil). Returns an error if the State is closed or the memory limit prevents allocation
// or registration, consuming any deferred VM memory error.
func (s *State) NewMetatable(name string) (*Table, bool, error) {
	if !s.ready() {
		return nil, false, ErrStateClosed
	}
	key, err := s.vm.InternKey(name)
	if err != nil {
		return nil, false, err
	}
	reg := s.vm.Registry()
	if existing := reg.RawGetStr(s.vm, key); existing.IsTable() {
		return &Table{state: s, raw: s.vm.AsTable(existing)}, false, nil
	}
	// Root the interned name across the metatable allocation and insertions (emergency GC recount).
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	if err := s.vm.PinTemp(vm.StringValue(key)); err != nil {
		return nil, false, err
	}
	mt, err := s.vm.NewTable(0, 4)
	if err != nil {
		return nil, false, err
	}
	if err := s.vm.GCCheckHostVal(vm.TableValue(mt)); err != nil {
		return nil, false, err
	}
	if err := s.vm.PinTemp(vm.TableValue(mt)); err != nil {
		return nil, false, err
	}
	nameKey, err := s.vm.InternKey("__name")
	if err != nil {
		return nil, false, err
	}
	if err := s.vm.PinTemp(vm.StringValue(nameKey)); err != nil {
		return nil, false, err
	}
	mt.RawSetStr(s.vm, nameKey, vm.StringValue(key))
	if err := s.vm.ConsumeMemErr(); err != nil {
		return nil, false, err
	}
	reg.RawSetStr(s.vm, key, vm.TableValue(mt))
	if err := s.vm.ConsumeMemErr(); err != nil {
		return nil, false, err
	}
	return &Table{state: s, raw: mt}, true, nil
}

func (s *State) rawMetatableByName(name string) *vm.Table {
	return s.vm.RawMetatableByName(name)
}

// GetMetatableByName retrieves a named metatable previously created with NewMetatable
// (analogous to luaL_getmetatable), or nil if none exists.
func (s *State) GetMetatableByName(name string) *Table {
	if !s.ready() {
		return nil
	}
	raw := s.rawMetatableByName(name)
	if raw == nil {
		return nil
	}
	return &Table{state: s, raw: raw}
}

// GetMetafield retrieves the raw field named event from v's metatable, or Nil() if v has
// no metatable or the field is absent (analogous to luaL_getmetafield).
func (s *State) GetMetafield(v Value, event string) Value {
	if !s.ready() {
		return vm.NilValue()
	}
	mt := s.vm.GetMetatableOf(v)
	if mt == nil {
		return vm.NilValue()
	}
	ls, ok := s.vm.LookupString(event)
	if !ok {
		return vm.NilValue()
	}
	return mt.RawGetStr(s.vm, ls)
}

// CallMeta looks up event in v's metatable and, if non-nil, calls it with v and returns
// (result, true, nil) (analogous to luaL_callmeta). Returns (Nil(), false, nil) when no
// such metafield exists.
func (s *State) CallMeta(v Value, event string) (Value, bool, error) {
	if !s.ready() {
		return vm.NilValue(), false, ErrStateClosed
	}
	mf := s.GetMetafield(v, event)
	if mf.IsNil() {
		return vm.NilValue(), false, nil
	}
	res, err := s.Call1(mf, v)
	if err != nil {
		return vm.NilValue(), true, err
	}
	return res, true, nil
}

// Globals returns this State's global environment table (_G / LUA_RIDX_GLOBALS), or nil if closed.
func (s *State) Globals() *Table {
	if !s.ready() {
		return nil
	}
	env := s.vm.GlobalEnv()
	if env == nil {
		return nil
	}
	return &Table{state: s, raw: env}
}

// Registry returns this State's Lua registry table (LUA_REGISTRYINDEX), or nil if closed.
func (s *State) Registry() *Table {
	if !s.ready() {
		return nil
	}
	reg := s.vm.Registry()
	if reg == nil {
		return nil
	}
	return &Table{state: s, raw: reg}
}

// Traceback returns a Lua 5.5 formatted stack traceback for th (or the active thread when th
// is nil), analogous to luaL_traceback(L, L1, msg, level). Returns "" if s is closed or th
// belongs to another State.
func (s *State) Traceback(th *Thread, msg string, level int) string {
	if !s.ready() {
		return ""
	}
	var rawTh *vm.Thread
	if th != nil {
		if !th.ready() || th.state != s {
			return ""
		}
		rawTh = th.raw
	}
	return s.vm.Traceback(rawTh, msg, msg != "", level)
}

// TestUserdata verifies that v is a full host userdata whose metatable matches the
// registry metatable named name and whose Go payload is assignable to T. When T is any,
// a matching full host userdata whose Go payload is nil returns (nil, true), distinguishing
// nil payload from metatable mismatch, non-userdata (including light userdata), or
// VM-internal userdata.
func (s *State) TestUserdata[T any](v Value, name string) (T, bool) {
	var zero T
	if !s.ready() {
		return zero, false
	}
	return s.vm.TestUserdata[T](v, name)
}

// CheckUserdata validates 1-based argument narg as a full userdata carrying registry
// metatable name and a payload assignable to T (analogous to luaL_checkudata), raising
// a Lua TypeError on mismatch.
func (s *State) CheckUserdata[T any](args []Value, narg int, name string) (T, error) {
	var zero T
	if !s.ready() {
		return zero, ErrStateClosed
	}
	return s.vm.CheckUserdata[T](args, narg, name)
}

// Handle is a GC-anchored host reference to a Lua Value (analogous to luaL_ref).
// While pinned, MoeLua's per-State Lua GC treats the referenced value as a live root.
type Handle struct {
	state *State
	id    vm.PinRef
	val   Value
}

func (s *State) pinInit(h *Handle, v Value) error {
	if s == nil || s.vm == nil {
		return ErrStateClosed
	}
	id, err := s.vm.Ref(v)
	if err != nil {
		return err
	}
	h.state = s
	h.id = id
	h.val = v
	return nil
}

// Pin anchors v as a live GC root in s until Release is called.
// Returns ErrStateClosed if s is nil or closed, or a typed ErrorMemory error if growing
// the State's pin table exceeds its configured memory limit.
// When anchoring multiple unpinned values together (such as multi-return results from
// DoString or Call) under SetMemoryLimit, use PinAll so the entire batch stays rooted
// across any pin-table growth.
func (s *State) Pin(v Value) (h *Handle, err error) {
	var hh Handle
	if err = s.pinInit(&hh, v); err == nil {
		h = &hh
	}
	return
}

// PinAll anchors every value in vals as a live GC root in s atomically before any
// pin-table growth can trigger emergency GC, returning one Handle per value.
// On failure, no handles are retained and ErrStateClosed or a typed ErrorMemory error is returned.
func (s *State) PinAll(vals ...Value) ([]*Handle, error) {
	if s == nil || s.vm == nil {
		return nil, ErrStateClosed
	}
	if len(vals) == 0 {
		return nil, nil
	}
	ids, err := s.vm.RefAll(vals...)
	if err != nil {
		return nil, err
	}
	backing := make([]Handle, len(ids))
	out := make([]*Handle, len(ids))
	for i, id := range ids {
		backing[i] = Handle{state: s, id: id, val: vals[i]}
		out[i] = &backing[i]
	}
	return out, nil
}

// Value returns the anchored Lua Value (or Nil if already released or state closed).
func (h *Handle) Value() Value {
	if h == nil || h.id == vm.NullPinRef || !h.state.ready() {
		return vm.NilValue()
	}
	return h.val
}

// Release unpins the reference so the Lua value may be collected when otherwise unreachable.
// Calling Release multiple times is safe and idempotent.
func (h *Handle) Release() {
	if h != nil && h.id != vm.NullPinRef {
		h.state.vm.Unref(h.id)
		h.id = vm.NullPinRef
	}
}

// CloseSlot identifies an active to-be-closed resource slot registered in a CloseScope.
type CloseSlot = vm.CloseSlot

// CloseScope manages Go-scoped to-be-closed Lua resources backed by the active thread's
// in-stack TBC delta chain (the Go equivalent of Lua 5.5 lua_toclose / lua_closeslot).
// Nested scopes on the same frame must be closed in strict LIFO order (matching defer);
// any unclosed resources on a returning native frame or debug hook are closed on frame exit.
//
// Typical usage:
//
//	sc := s.OpenCloseScope()
//	defer func() { err = sc.Close(err) }()
//	slot, err := sc.ToClose(resource)
//	...
//	if err := sc.CloseSlot(slot); err != nil { ... }
type CloseScope = vm.CloseScope

// OpenCloseScope opens a lexical Go host scope for to-be-closed Lua resources on the
// currently executing thread.
func (s *State) OpenCloseScope() CloseScope {
	if !s.ready() {
		return CloseScope{}
	}
	return s.vm.OpenCloseScope()
}

// GoFunc is a Go function callable from Lua.
type GoFunc func(s *State, args []Value) ([]Value, error)

// GoFunc1 is a zero-allocation single-return Go function callable from Lua.
type GoFunc1 func(s *State, args []Value) (Value, error)

// NewFunc wraps a GoFunc as a Lua callable Value with optional Lua-visible, GC-traced
// upvalues (analogous to PUC-Rio lua_pushcclosure) after checking and accounting against
// the State's memory limit. At most 255 upvalues (vm.MaxNativeUpvals) may be bound;
// callbacks read and mutate their bound upvalues via (*State).Upvalue and (*State).SetUpvalue.
// The returned closure Value itself must remain reachable in Lua (or pinned via (*State).Pin)
// for the closure and its upvalue slots to stay alive; holding it only in a Go variable does
// not root it.
func (s *State) NewFunc(name string, fn GoFunc, upvals ...Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if fn == nil {
		return vm.NilValue(), nil
	}
	v, err := s.vm.NewNativeWithUpvals(newNativeGoFunc(name, fn), upvals)
	if err != nil {
		return vm.NilValue(), err
	}
	if err := s.vm.GCCheckHostVal(v); err != nil {
		return vm.NilValue(), err
	}
	return v, nil
}

// NewFunc1 wraps a single-return GoFunc1 as a Lua callable Value with zero per-call
// return-slice allocation and optional Lua-visible, GC-traced upvalues (analogous to
// PUC-Rio lua_pushcclosure). At most 255 upvalues (vm.MaxNativeUpvals) may be bound.
// Like NewFunc, the returned closure Value must stay reachable in Lua (or pinned) to keep
// the closure and its bound upvalues alive.
func (s *State) NewFunc1(name string, fn GoFunc1, upvals ...Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if fn == nil {
		return vm.NilValue(), nil
	}
	v, err := s.vm.NewNativeWithUpvals(&vm.NativeFunc{
		Name:        name,
		Collectable: true,
		FastFn: func(raw *vm.State, args []vm.Value) (vm.Value, error) {
			return fn(wrapVMState(raw), args)
		},
	}, upvals)
	if err != nil {
		return vm.NilValue(), err
	}
	if err := s.vm.GCCheckHostVal(v); err != nil {
		return vm.NilValue(), err
	}
	return v, nil
}

// Upvalue returns the 1-based n-th Lua upvalue of the currently executing host Go callback
// and true, or (Nil(), false) if s is closed, no host Go callback is active, or n is outside
// [1, nUpvals]. A valid slot holding nil returns (Nil(), true). Unlike C lua_upvalueindex
// inside debug hooks, Go host hooks are intentionally isolated from the hooked frame's
// upvalues (returning false), while nested Call/Call1 callbacks invoked from a hook still
// access their own upvalues.
func (s *State) Upvalue(n int) (Value, bool) {
	if !s.ready() || n < 1 {
		return vm.NilValue(), false
	}
	return s.vm.CurrentUpvalue(n - 1)
}

// SetUpvalue stores val in the 1-based n-th Lua upvalue slot of the currently executing
// host Go callback with Lua 5.5.1's forward GC write barrier, returning false if s is
// closed, no host Go callback is active (including inside Go host hooks), or n is outside
// [1, nUpvals].
func (s *State) SetUpvalue(n int, val Value) bool {
	if !s.ready() || n < 1 {
		return false
	}
	return s.vm.SetCurrentUpvalue(n-1, val)
}

// RegisterFunc installs a GoFunc with optional Lua upvalues as a global variable in _G.
func (s *State) RegisterFunc(name string, fn GoFunc, upvals ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if fn == nil {
		return nil
	}
	v, err := s.NewFunc(name, fn, upvals...)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// RegisterFunc1 installs a zero-allocation single-return GoFunc1 with optional Lua upvalues
// as a global variable in _G.
func (s *State) RegisterFunc1(name string, fn GoFunc1, upvals ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if fn == nil {
		return nil
	}
	v, err := s.NewFunc1(name, fn, upvals...)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// SetGlobal assigns a global in registry[LUA_RIDX_GLOBALS], honoring __newindex.
// Allocation and metamethod errors are returned to the caller.
func (s *State) SetGlobal(name string, v Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.SetGlobalMM(name, v)
}

// GetGlobal retrieves a global from registry[LUA_RIDX_GLOBALS], honoring __index.
// Allocation and metamethod errors are returned to the caller.
func (s *State) GetGlobal(name string) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.GetGlobalMM(name)
}

// Compile compiles Lua 5.5.1 source text into a *Chunk while honoring this State's
// memory limit.
func (s *State) Compile(name, src string) (*Chunk, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	p, err := s.vm.CompileString(name, src)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// CompileReader streams Lua 5.5.1 source text from r into a *Chunk while honoring this State's
// memory limit.
func (s *State) CompileReader(name string, r io.Reader) (*Chunk, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	p, err := s.vm.CompileReader(name, r)
	if err != nil {
		return nil, err
	}
	return &Chunk{proto: p}, nil
}

// Load instantiates an immutable *Chunk as a Lua closure bound to this State's _ENV.
func (s *State) Load(chunk *Chunk) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if chunk == nil || chunk.proto == nil {
		return vm.NilValue(), fmt.Errorf("moelua: nil chunk")
	}
	cl, err := s.vm.Load(chunk.proto)
	if err != nil {
		return vm.NilValue(), err
	}
	v := vm.ClosureValue(cl)
	if err := s.vm.GCCheckHostVal(v); err != nil {
		return vm.NilValue(), err
	}
	return v, nil
}

// LoadReader streams a Lua 5.5.1 text or binary chunk from r (stripping UTF-8 BOM and
// leading '#' line) and binds it as a closure against this State's _ENV.
func (s *State) LoadReader(chunkName string, r io.Reader) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	v, err := s.vm.LoadChunkReader(r, chunkName)
	if err != nil {
		return vm.NilValue(), err
	}
	if err := s.vm.GCCheckHostVal(v); err != nil {
		return vm.NilValue(), err
	}
	return v, nil
}

// ToString returns a safe Go string copy of a Lua string Value, or ("", false) if v is not a string
// or s is closed. Copying guarantees the returned Go string remains valid after Lua GC or State.Close.
func (s *State) ToString(v Value) (string, bool) {
	if !s.ready() || !v.IsString() {
		return "", false
	}
	return strings.Clone(s.vm.StringData(s.vm.AsString(v))), true
}

// Error wraps an arbitrary Lua Value v as a *LuaError to return from GoFunc / GoFunc1
// callbacks (analogous to PUC-Rio lua_error). Only the State's canonical interned short
// "not enough memory" string object (not an external string with the same bytes) is
// classified as ErrorMemory and bypasses enclosing message handlers per Lua 5.5.1
// lapi.c:1264-1265.
func (s *State) Error(v Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.Error(v)
}

// Call invokes a Lua function, GoFunc, or callable table/userdata with args.
func (s *State) Call(fn Value, args ...Value) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.Call(fn, args...)
}

// Call1 invokes fn(args...) and returns its first result (or Nil if none) with zero
// return-slice allocation on the hot Lua closure path.
func (s *State) Call1(fn Value, args ...Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.Call1(fn, args...)
}

// CallProtected invokes fn(args...) in protected mode with optional Lua function message
// handler msgh (pass Nil() for no handler), analogous to PUC-Rio lua_pcall(L, nargs, LUA_MULTRET, ef).
// Caught Lua errors are returned as *LuaError carrying the Lua Value and ErrorKind.
func (s *State) CallProtected(fn Value, msgh Value, args ...Value) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.CallProtected(fn, msgh, args...)
}

// CallProtected1 invokes fn(args...) in protected mode with optional Lua function message
// handler msgh (pass Nil() for no handler) and returns its first result with zero
// return-slice allocation, analogous to PUC-Rio lua_pcall(L, nargs, 1, ef).
func (s *State) CallProtected1(fn Value, msgh Value, args ...Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.CallProtected1(fn, msgh, args...)
}

// CallProtectedWithHandler invokes fn(args...) in protected mode with an optional Go
// MessageHandler (pass nil for no handler). The Go handler runs on a real native frame
// while the failing call stack is still live and allocates zero Lua Arena/GoRefs slots.
func (s *State) CallProtectedWithHandler(fn Value, msgh MessageHandler, args ...Value) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.CallProtectedWithOwnerHandler(fn, msgh, args...)
}

// CallProtected1WithHandler invokes fn(args...) in protected mode with an optional Go
// MessageHandler (pass nil for no handler) and returns its first result with zero
// return-slice allocation.
func (s *State) CallProtected1WithHandler(fn Value, msgh MessageHandler, args ...Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.CallProtected1WithOwnerHandler(fn, msgh, args...)
}

// DoString compiles and executes a Lua 5.5.1 source snippet.
func (s *State) DoString(src string) ([]Value, error) {
	return s.DoStringNamed("=(dostring)", src)
}

// DoStringNamed compiles and executes a Lua 5.5.1 source snippet with a custom chunk name.
func (s *State) DoStringNamed(name, src string) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	// Match luaL_loadbufferx -> lapi.c:1125 (lua_load): check GC before compiling/parsing.
	if err := s.vm.GCCheckHostVal(vm.NilValue()); err != nil {
		return nil, err
	}
	p, err := s.vm.CompileString(name, src)
	if err != nil {
		return nil, err
	}
	cl, err := s.vm.LoadOwned(p)
	if err != nil {
		return nil, err
	}
	fn := vm.ClosureValue(cl)
	if err := s.vm.GCCheckHostVal(fn); err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoReader streams and executes a Lua 5.5.1 text or binary chunk from r (handling UTF-8 BOM
// and initial '#' comment line) without buffering the entire input in memory first.
func (s *State) DoReader(chunkName string, r io.Reader) ([]Value, error) {
	fn, err := s.LoadReader(chunkName, r)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoFile streams and executes a Lua 5.5.1 source or binary file (handling UTF-8 BOM and initial '#' comment).
func (s *State) DoFile(path string) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	fn, err := s.vm.LoadFile(path)
	if err != nil {
		return nil, err
	}
	if err := s.vm.GCCheckHostVal(fn); err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoBytes loads and executes raw Lua text or binary bytes (stripping UTF-8 BOM and leading '#' line).
func (s *State) DoBytes(chunkName string, data []byte) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	fn, err := s.vm.LoadChunk(data, chunkName)
	if err != nil {
		return nil, err
	}
	if err := s.vm.GCCheckHostVal(fn); err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// Table is a typed handle to a Lua table bound to a State.
type Table struct {
	state *State
	raw   *vm.Table
}

func (t *Table) ready() bool {
	return t != nil && t.raw != nil && t.state.ready()
}

// NewTable allocates a new Lua table after checking and accounting for its requested
// storage against the State's memory limit, returning an error if the State is closed or
// allocation exceeds the limit.
func (s *State) NewTable(nseq, nrec int) (*Table, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	raw, err := s.vm.NewTable(nseq, nrec)
	if err != nil {
		return nil, err
	}
	if err := s.vm.GCCheckHostVal(vm.TableValue(raw)); err != nil {
		return nil, err
	}
	return &Table{state: s, raw: raw}, nil
}

// TableOf wraps a Lua table Value into a *Table helper (returns nil if v is not a table or s is closed).
func (s *State) TableOf(v Value) *Table {
	if !s.ready() || !v.IsTable() {
		return nil
	}
	return &Table{state: s, raw: s.vm.AsTable(v)}
}

// Value returns the underlying Lua Value (Nil if t is nil or its State is closed).
func (t *Table) Value() Value {
	if !t.ready() {
		return vm.NilValue()
	}
	return vm.TableValue(t.raw)
}

// Raw returns the underlying *vm.Table (nil if t is nil or its State is closed).
func (t *Table) Raw() *vm.Table {
	if !t.ready() {
		return nil
	}
	return t.raw
}

// Len returns the raw sequence length (#t).
func (t *Table) Len() int64 {
	if !t.ready() {
		return 0
	}
	return t.raw.Len(t.state.vm)
}

// Get returns rawget(t, key).
func (t *Table) Get(key Value) Value {
	if !t.ready() {
		return vm.NilValue()
	}
	return t.raw.RawGet(t.state.vm, key)
}

// Set performs rawset(t, key, val), returning an error if the State is closed, key is invalid,
// or memory limit is exceeded.
func (t *Table) Set(key, val Value) error {
	if !t.ready() {
		return ErrStateClosed
	}
	// Root the table and operands atomically across any tempRoots spill or array/hash growth.
	mark := t.state.vm.PinTempMark()
	defer t.state.vm.UnpinTemp(mark)
	if err := t.state.vm.PinTemp(vm.TableValue(t.raw), key, val); err != nil {
		return err
	}
	if err := t.raw.RawSet(t.state.vm, key, val); err != nil {
		_ = t.state.vm.ConsumeMemErr()
		return err
	}
	return t.state.vm.ConsumeMemErr()
}

// GetInt returns rawget(t, i).
func (t *Table) GetInt(i int64) Value {
	if !t.ready() {
		return vm.NilValue()
	}
	return t.raw.RawGetInt(t.state.vm, i)
}

// SetInt performs rawset(t, i, val), returning an error if the State is closed or memory limit is exceeded.
func (t *Table) SetInt(i int64, val Value) error {
	if !t.ready() {
		return ErrStateClosed
	}
	t.raw.RawSetInt(t.state.vm, i, val)
	return t.state.vm.ConsumeMemErr()
}

// GetString returns rawget(t, key).
func (t *Table) GetString(key string) Value {
	if !t.ready() {
		return vm.NilValue()
	}
	ls, ok := t.state.vm.LookupString(key)
	if !ok {
		return vm.NilValue()
	}
	return t.raw.RawGetStr(t.state.vm, ls)
}

// SetString performs rawset(t, key, val), returning an error if the State is closed or memory limit is exceeded.
func (t *Table) SetString(key string, val Value) error {
	if !t.ready() {
		return ErrStateClosed
	}
	mark := t.state.vm.PinTempMark()
	defer t.state.vm.UnpinTemp(mark)
	var ls *vm.LuaString
	if val.IsNil() {
		var ok bool
		ls, ok = t.state.vm.LookupString(key)
		if !ok {
			return nil
		}
		if err := t.state.vm.PinTemp(vm.TableValue(t.raw), vm.StringValue(ls)); err != nil {
			return err
		}
	} else {
		// Root val and t (possibly held only by Go) atomically across key allocation so an
		// emergency GC triggered by tempRoots spill or Intern recounts both operands.
		if err := t.state.vm.PinTemp(val, vm.TableValue(t.raw)); err != nil {
			return err
		}
		var err error
		ls, err = t.state.vm.InternKey(key)
		if err != nil {
			return err
		}
		if err := t.state.vm.PinTemp(vm.StringValue(ls)); err != nil {
			return err
		}
	}
	t.raw.RawSetStr(t.state.vm, ls, val)
	return t.state.vm.ConsumeMemErr()
}

// Metatable returns t's metatable, or nil if none is set (or t/State is closed).
func (t *Table) Metatable() *Table {
	if !t.ready() {
		return nil
	}
	mt := t.raw.Metatable(t.state.vm)
	if mt == nil {
		return nil
	}
	return &Table{state: t.state, raw: mt}
}

// SetMetatable sets or clears (when mt == nil) t's metatable.
func (t *Table) SetMetatable(mt *Table) error {
	if !t.ready() {
		return ErrStateClosed
	}
	return t.state.SetMetatable(t.Value(), mt)
}

// Next returns the next (key, value) pair after key in t, matching Lua next(t, key).
// Pass Nil() for key to start iteration. When no more entries exist, ok is false and err is nil.
func (t *Table) Next(key Value) (nextKey, nextVal Value, ok bool, err error) {
	if !t.ready() {
		return vm.NilValue(), vm.NilValue(), false, ErrStateClosed
	}
	nk, nv, err := t.raw.Next(t.state.vm, key)
	if err != nil {
		return vm.NilValue(), vm.NilValue(), false, err
	}
	if nk.IsNil() {
		return vm.NilValue(), vm.NilValue(), false, nil
	}
	return nk, nv, true, nil
}

// ForEach iterates over all raw entries in t using Lua next() traversal order,
// stopping early and returning the error if fn returns a non-nil error.
// The table and current key/value are kept rooted during iteration so GC inside fn
// cannot reclaim them.
func (t *Table) ForEach(fn func(key, val Value) error) error {
	if !t.ready() {
		return ErrStateClosed
	}
	if fn == nil {
		return nil
	}
	v := t.state.vm
	mark := v.PinTempMark()
	defer v.UnpinTemp(mark)
	if err := v.PinTemp(vm.TableValue(t.raw)); err != nil {
		return err
	}
	iterMark := v.PinTempMark()
	pinnedIter := false
	k := vm.NilValue()
	for {
		nk, nv, ok, err := t.Next(k)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if pinnedIter {
			v.UnpinTemp(iterMark)
			pinnedIter = false
		}
		if nk.IsGCObject() || nv.IsGCObject() {
			if err := v.PinTemp(nk, nv); err != nil {
				return err
			}
			pinnedIter = true
		}
		if err := fn(nk, nv); err != nil {
			return err
		}
		k = nk
	}
}

// ThreadStatus identifies the lifecycle state of a Lua coroutine Thread.
type ThreadStatus = vm.ThreadStatus

const (
	ThreadOK        ThreadStatus = vm.ThreadOK        // fresh coroutine (ready to start) or running
	ThreadSuspended ThreadStatus = vm.ThreadSuspended // suspended via coroutine.yield
	ThreadNormal    ThreadStatus = vm.ThreadNormal    // active coroutine resuming another coroutine
	ThreadDead      ThreadStatus = vm.ThreadDead      // finished, errored, or closed
)

// Thread is a handle to a Lua 5.5 coroutine bound to a State.
// Hold a Pin(th.Value()) handle if a Go-created Thread must stay alive across
// CollectGarbage() without being referenced from Lua globals/tables.
type Thread struct {
	state *State
	raw   *vm.Thread
}

func (th *Thread) ready() bool {
	return th != nil && th.raw != nil && th.state.ready()
}

// NewThread creates a new suspended coroutine ready to execute fn (analogous to coroutine.create).
func (s *State) NewThread(fn Value) (*Thread, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	if err := s.vm.PinTemp(fn); err != nil {
		return nil, err
	}
	raw, err := s.vm.NewThread(fn)
	if err != nil {
		return nil, err
	}
	return &Thread{state: s, raw: raw}, nil
}

// ThreadOf wraps a Lua thread Value into a *Thread handle (returns nil if v is not a thread or s is closed).
func (s *State) ThreadOf(v Value) *Thread {
	if !s.ready() || !v.IsThread() {
		return nil
	}
	return &Thread{state: s, raw: s.vm.AsThread(v)}
}

// Value returns the underlying Lua thread Value (Nil if th is nil or its State is closed).
func (th *Thread) Value() Value {
	if !th.ready() {
		return vm.NilValue()
	}
	return vm.ThreadValue(th.raw)
}

// Raw returns the underlying *vm.Thread (nil if th is nil or its State is closed).
func (th *Thread) Raw() *vm.Thread {
	if !th.ready() {
		return nil
	}
	return th.raw
}

// Status returns the internal ThreadStatus of th (ThreadDead if nil or closed).
// Note that a freshly created Thread has internal status ThreadOK before its first
// Resume, while StatusString reports "suspended" per Lua's coroutine.status().
func (th *Thread) Status() ThreadStatus {
	if !th.ready() {
		return ThreadDead
	}
	return th.raw.Status()
}

// StatusString returns Lua's coroutine.status(co) string ("suspended", "running", "normal", or "dead").
func (th *Thread) StatusString() string {
	if !th.ready() {
		return "dead"
	}
	return th.raw.StatusString(th.state.vm)
}

// Resume starts or resumes th with args. When err is nil, yielded is true if th suspended
// via coroutine.yield(results...) and false if th returned normally with results.
func (th *Thread) Resume(args ...Value) (results []Value, yielded bool, err error) {
	if !th.ready() {
		return nil, false, ErrStateClosed
	}
	return th.state.vm.Resume(th.raw, args...)
}

// Close closes a suspended or dead coroutine and executes any pending <close>
// to-be-closed variable metamethods (analogous to coroutine.close).
func (th *Thread) Close() error {
	if !th.ready() {
		return ErrStateClosed
	}
	return th.state.vm.CloseThread(th.raw)
}

func (s *State) setHostHook(th *vm.Thread, fn HostHookFunc, mask HookMask, count int) error {
	var rawFn vm.HostHookFunc
	if fn != nil {
		rawFn = func(raw *vm.State, _ *vm.Thread, event vm.HookEvent, line int) error {
			return fn(wrapVMState(raw), event, line)
		}
	}
	return s.vm.SetHostHook(th, rawFn, mask, count)
}

// SetHostHook installs or clears a Go-level debug hook on the currently executing thread
// (analogous to PUC-Rio lua_sethook). Passing fn == nil or mask == 0 (with count <= 0)
// disables hooks on that thread.
func (s *State) SetHostHook(fn HostHookFunc, mask HookMask, count int) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.setHostHook(nil, fn, mask, count)
}

// SetHostHook installs or clears a Go-level debug hook on th (analogous to PUC-Rio lua_sethook).
// Passing fn == nil or mask == 0 (with count <= 0) disables hooks on th.
func (th *Thread) SetHostHook(fn HostHookFunc, mask HookMask, count int) error {
	if !th.ready() {
		return ErrStateClosed
	}
	return th.state.setHostHook(th.raw, fn, mask, count)
}

// FormatValue formats any Lua Value owned by s as a Go string (matching tostring without metamethods).
// Returned strings are safely cloned copies independent of Lua GC or State.Close.
func (s *State) FormatValue(v Value) string {
	if !s.ready() {
		return ""
	}
	return s.vm.FormatValue(v)
}

// ObjTypeName returns Lua 5.5.1's human-readable type name for v, honoring mt.__name
// and reporting "light userdata" for light userdata (matching lauxlib.c:luaL_typeerror).
func (s *State) ObjTypeName(v Value) string {
	if !s.ready() {
		return ""
	}
	return s.vm.ObjTypeName(v)
}

// IsNumber reports whether v is a number or a string convertible to a Lua numeral
// (analogous to lua_isnumber).
func (s *State) IsNumber(v Value) bool {
	if !s.ready() {
		return false
	}
	return s.vm.IsNumber(v)
}

// ToNumber converts a Lua number or numeric string to float64 (analogous to lua_tonumberx).
func (s *State) ToNumber(v Value) (float64, bool) {
	if !s.ready() {
		return 0, false
	}
	return s.vm.ToNumber(v)
}

// ToInteger converts a Lua number or numeric string to an exact int64 (analogous to lua_tointegerx).
func (s *State) ToInteger(v Value) (int64, bool) {
	if !s.ready() {
		return 0, false
	}
	return s.vm.ToInteger(v)
}

// FormatNumber formats an int or float Value into Lua 5.5.1's canonical decimal string
// without allocating in the Lua VM (analogous to lua_numbertocstring).
func (s *State) FormatNumber(v Value) (string, bool) {
	if !s.ready() {
		return "", false
	}
	return s.vm.FormatNumber(v)
}

// StringToNumber parses the entire Go string str as a Lua 5.5.1 numeral without allocating
// in the Lua VM (analogous to lua_stringtonumber, except that Go strings are length-delimited
// rather than NUL-terminated so embedded NUL bytes are rejected instead of ignored).
func (s *State) StringToNumber(str string) (Value, bool) {
	if !s.ready() {
		return vm.NilValue(), false
	}
	return s.vm.StringToNumber(str)
}

// ToPointer returns a unique non-zero identifier for reference Lua values and 0 for
// nil, booleans, numbers, and null light userdata (analogous to lua_topointer).
func (s *State) ToPointer(v Value) uintptr {
	if !s.ready() {
		return 0
	}
	return s.vm.ToPointer(v)
}

// CoerceString implements lua_tolstring: returns (v, cloned, true, nil) for strings,
// converts numbers into Arena-backed Lua strings with memory accounting and GC pacing,
// and returns (Nil(), "", false, nil) for other types.
func (s *State) CoerceString(v Value) (Value, string, bool, error) {
	if !s.ready() {
		return vm.NilValue(), "", false, ErrStateClosed
	}
	return s.vm.CoerceString(v)
}

// ToStringMeta converts v to a Lua string Value and cloned Go string honoring __tostring
// and __name metamethods (analogous to luaL_tolstring).
func (s *State) ToStringMeta(v Value) (Value, string, error) {
	if !s.ready() {
		return vm.NilValue(), "", ErrStateClosed
	}
	return s.vm.ToStringMeta(v)
}

// FormatString formats a Lua string using PUC-Rio lua_pushfstring specifiers
// (%%, %s, %c, %d, %I, %f, %p, %U; unknown %X kept verbatim) with VM memory accounting
// and GC pacing. Format and %s arguments stop at the first NUL byte per C strings; %c
// emits raw bytes without NUL truncation. Zero pointers under %p format deterministically
// as "0x0" (distinct from C lua_pushfstring's libc-dependent snprintf("%p", NULL) and
// Lua string.format("%p", nil)'s "(null)").
func (s *State) FormatString(format string, args ...any) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.FormatString(format, args...)
}

// Where returns the "short_src:line: " prefix for the Lua frame at level (0 = current,
// 1 = caller), or "" if unavailable (analogous to luaL_where).
func (s *State) Where(level int) string {
	if !s.ready() {
		return ""
	}
	return s.vm.Where(level)
}

// Errorf formats a Lua runtime error prefixed with Where(1) using lua_pushfstring
// specifiers (analogous to luaL_error).
func (s *State) Errorf(format string, args ...any) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.Errorf(format, args...)
}

// ArgError formats a Lua 5.5.1 bad-argument error for 1-based argument narg
// (analogous to luaL_argerror).
func (s *State) ArgError(narg int, extraMsg string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.ArgError(narg, extraMsg)
}

// TypeError formats a Lua 5.5.1 type mismatch error for 1-based argument narg in args
// (analogous to luaL_typeerror).
func (s *State) TypeError(args []Value, narg int, tname string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.TypeError(args, narg, tname)
}

// ArgCheck raises ArgError(narg, extraMsg) when cond is false (analogous to luaL_argcheck).
func (s *State) ArgCheck(cond bool, narg int, extraMsg string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.ArgCheck(cond, narg, extraMsg)
}

// ArgExpected raises TypeError(args, narg, tname) when cond is false (analogous to luaL_argexpected).
func (s *State) ArgExpected(cond bool, args []Value, narg int, tname string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.ArgExpected(cond, args, narg, tname)
}

// CheckAny verifies that 1-based argument narg is present (even if nil) and returns it
// (analogous to luaL_checkany).
func (s *State) CheckAny(args []Value, narg int) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.CheckAny(args, narg)
}

// CheckType verifies that 1-based argument narg has exact Lua type want and returns it
// (analogous to luaL_checktype).
func (s *State) CheckType(args []Value, narg int, want ValueType) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.CheckType(args, narg, want)
}

// CheckString validates 1-based argument narg as a Lua string or number and returns a
// cloned Go string (analogous to luaL_checklstring).
func (s *State) CheckString(args []Value, narg int) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	return s.vm.CheckString(args, narg)
}

// OptString returns def when 1-based argument narg is missing or nil, otherwise CheckString
// (analogous to luaL_optlstring).
func (s *State) OptString(args []Value, narg int, def string) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	return s.vm.OptString(args, narg, def)
}

// CheckNumber validates 1-based argument narg as a Lua number or numeric string
// (analogous to luaL_checknumber).
func (s *State) CheckNumber(args []Value, narg int) (float64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.CheckNumber(args, narg)
}

// OptNumber returns def when 1-based argument narg is missing or nil, otherwise CheckNumber
// (analogous to luaL_optnumber).
func (s *State) OptNumber(args []Value, narg int, def float64) (float64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.OptNumber(args, narg, def)
}

// CheckInt validates 1-based argument narg as an exact Lua integer (analogous to luaL_checkinteger).
func (s *State) CheckInt(args []Value, narg int) (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.CheckInt(args, narg)
}

// OptInt returns def when 1-based argument narg is missing or nil, otherwise CheckInt
// (analogous to luaL_optinteger).
func (s *State) OptInt(args []Value, narg int, def int64) (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.OptInt(args, narg, def)
}

// CheckOption validates required 1-based argument narg against opts and returns its
// 0-based index (analogous to luaL_checkoption with def == NULL).
func (s *State) CheckOption(args []Value, narg int, opts []string) (int, error) {
	if !s.ready() {
		return -1, ErrStateClosed
	}
	return s.vm.CheckOption(args, narg, opts)
}

// OptOption validates optional 1-based argument narg against opts, substituting def
// (including "") when narg is missing or nil, and returns its 0-based index
// (analogous to luaL_checkoption with non-NULL def).
func (s *State) OptOption(args []Value, narg int, def string, opts []string) (int, error) {
	if !s.ready() {
		return -1, ErrStateClosed
	}
	return s.vm.OptOption(args, narg, def, opts)
}

// RawEqual implements Lua 5.5 rawequal(a, b) for Values owned by s.
func (s *State) RawEqual(a, b Value) bool {
	if !s.ready() {
		return false
	}
	return s.vm.RawEqual(a, b)
}

// GetTable evaluates obj[key] honoring __index metamethods (analogous to lua_gettable).
func (s *State) GetTable(obj, key Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.GetTable(obj, key)
}

// GetField evaluates obj[key] honoring __index metamethods (analogous to lua_getfield).
func (s *State) GetField(obj Value, key string) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.GetField(obj, key)
}

// GetIndex evaluates obj[idx] honoring __index metamethods (analogous to lua_geti).
func (s *State) GetIndex(obj Value, idx int64) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.GetIndex(obj, idx)
}

// SetTable assigns obj[key] = val honoring __newindex metamethods (analogous to lua_settable).
func (s *State) SetTable(obj, key, val Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.SetTable(obj, key, val)
}

// SetField assigns obj[key] = val honoring __newindex metamethods (analogous to lua_setfield).
func (s *State) SetField(obj Value, key string, val Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.SetField(obj, key, val)
}

// SetIndex assigns obj[idx] = val honoring __newindex metamethods (analogous to lua_seti).
func (s *State) SetIndex(obj Value, idx int64, val Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.SetIndex(obj, idx, val)
}

// Arith performs the Lua 5.5.1 arithmetic or bitwise operation op on a and b honoring metamethods
// (analogous to lua_arith). For unary operators (ArithUnm, ArithBNot), b is ignored and a is
// passed as both operands to any metamethod.
func (s *State) Arith(op ArithOp, a, b Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.Arith(op, a, b)
}

// Compare compares a and b according to op honoring __eq, __lt, or __le metamethods
// (analogous to lua_compare).
func (s *State) Compare(op CompareOp, a, b Value) (bool, error) {
	if !s.ready() {
		return false, ErrStateClosed
	}
	return s.vm.Compare(op, a, b)
}

// Concat concatenates vals right-to-left honoring __concat metamethods (analogous to lua_concat).
// With zero values it returns ""; with one value it returns vals[0] unchanged.
func (s *State) Concat(vals ...Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.Concat(vals...)
}

// Len evaluates the Lua length operation `#v` honoring __len metamethods and returns the
// resulting Value without integer coercion (analogous to lua_len).
func (s *State) Len(v Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.Len(v)
}

// LenInt evaluates `#v` honoring __len metamethods and coerces the result to an exact int64
// (analogous to luaL_len).
func (s *State) LenInt(v Value) (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.TableLen(v)
}
