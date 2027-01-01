package moelua

import (
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync/atomic"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/bytecode"
	"github.com/yuchanns/moelua/internal/compiler"
	"github.com/yuchanns/moelua/internal/vm"
)

// LuaVersionNum is the Lua 5.5 numeric version constant (matching lua.h LUA_VERSION_NUM = 505).
const LuaVersionNum = vm.LuaVersionNum

// Version returns Lua 5.5's numeric version (505, matching PUC-Rio lua_version).
func Version() float64 { return float64(LuaVersionNum) }

// ErrBufferClosed is returned when operations are attempted on a finished or closed Buffer.
var ErrBufferClosed = vm.ErrBufferClosed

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

// WarnFunc receives Lua warning fragments emitted via warn(), State.Warning, or VM
// finalizer errors (matching PUC-Rio lua_WarnFunction). When toCont is true, the warning
// message continues in the next call.
type WarnFunc = vm.WarnFunc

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

type optionKind uint8

const (
	optionInput optionKind = iota + 1
	optionExtra
	optionSeed
	optionOutput
	optionErrorOutput
	optionWarnings
	optionWarnFunc
	optionMemoryLimit
	optionMemoryResource
	optionFS
	optionNoEnv
	optionLibs
	optionPreloadLibs
	optionPreload
	optionJIT
)

// Option configures a newly created State or Template.
type Option struct {
	kind optionKind
	flag bool
	u32  uint32
	i64  int64
	str  string
	val  any
}

type stateConfig struct {
	in          io.Reader
	out         io.Writer
	errOut      io.Writer
	memRes      MemoryResource
	fsList      []fs.FS
	preloads    []preloadSpec
	warnFn      WarnFunc
	extra       any
	memLimit    int64
	libs        LibMask
	preloadLibs LibMask
	seed        uint32
	hasLibs     bool
	noEnv       bool
	jit         bool
	hasIn       bool
	hasErrOut   bool
	hasWarnings bool
	warnings    bool
	hasWarnFn   bool
	hasExtra    bool
	hasSeed     bool
}

// WithInput redirects io.stdin, default io.read/io.lines, loadfile() from stdin,
// debug.debug(), and StdinReader/ReadStdinLine to r. Passing nil keeps os.Stdin.
// Child processes (os.execute, io.popen) inherit r directly when r is an *os.File;
// non-*os.File Go io.Reader values use /dev/null for child stdin to avoid deadlocks,
// concurrent reader races, and pre-draining host streams. When passed to NewTemplate,
// r is active only during setup and is not retained by the resulting Template.
func WithInput(r io.Reader) Option {
	return Option{kind: optionInput, val: r}
}

// WithExtra attaches an arbitrary Go host context value to the State (analogous to
// PUC-Rio lua_getextraspace). Retrieve it via State.Extra[T](). When passed to NewTemplate,
// v is active only during setup and is not retained by the resulting Template.
func WithExtra(v any) Option {
	return Option{kind: optionExtra, val: v}
}

// WithSeed configures the initial per-State or per-Template string hash seed (analogous to
// PUC-Rio Lua 5.5 lua_newstate(f, ud, seed)). When passed to New, both stdlib and dynamic
// strings share the exact seed; when passed to NewTemplate, all cloned States inherit the
// Template's seed automatically. Passing a conflicting WithSeed to Template.NewState is
// rejected so a single State never mixes two string hash seeds. When omitted, each State
// receives an independent random seed.
func WithSeed(seed uint32) Option {
	return Option{kind: optionSeed, u32: seed}
}

// WithOutput redirects Lua print() output to w.
func WithOutput(w io.Writer) Option {
	return Option{kind: optionOutput, val: w}
}

// WithErrorOutput redirects default warning, debug.debug(), and child-process stderr output
// to w. Passing nil silences default error output via io.Discard (without disabling a custom
// WarnFunc); omitting this option keeps os.Stderr.
func WithErrorOutput(w io.Writer) Option {
	return Option{kind: optionErrorOutput, val: w}
}

// WithWarnings configures whether the default Lua warning handler starts enabled
// (default true, matching PUC-Rio luaL_newstate).
func WithWarnings(on bool) Option {
	return Option{kind: optionWarnings, flag: on}
}

// WithWarnFunc installs a custom Lua warning callback on the constructed State (analogous
// to PUC-Rio lua_setwarnf). When passed to NewTemplate, fn is active only during template
// setup and is not retained by the resulting Template; pass WithWarnFunc to Template.NewState
// to install a callback on cloned States.
func WithWarnFunc(fn WarnFunc) Option {
	return Option{kind: optionWarnFunc, val: fn}
}

// WithMemoryLimit sets a per-State VM-accounted memory cap in bytes (<= 0 disables the cap).
// It applies from State or Template construction and option configuration onward (excluding
// shared immutable Template data when cloning via Template.NewState), tracking Lua tables,
// strings, closures, threads, and stack growth and triggering at most one emergency GC recount
// (without running __gc finalizers mid-allocation) before raising a recoverable Lua
// "not enough memory" error. It is a soft VM-level resource guard rather than an OS RSS cgroup.
func WithMemoryLimit(bytes int64) Option {
	return Option{kind: optionMemoryLimit, i64: bytes}
}

// WithMemoryResource configures a custom per-State MemoryResource supplying backing byte
// blocks for the State's noscan Arena and external Lua byte buffers (nil uses Go's default
// heap allocator). When passed to NewTemplate, the resource is used during template
// bootstrap/setup and all its blocks are released before NewTemplate returns so the
// resulting Template holds zero references to the caller's resource. When passed to
// Template.NewState, shared immutable Template data is excluded and only per-State clone
// and runtime blocks are allocated from res.
func WithMemoryResource(res MemoryResource) Option {
	return Option{kind: optionMemoryResource, val: res}
}

// WithFS registers an io/fs.FS (such as embed.FS or os.DirFS) as a Lua require() module searcher
// right after package.preload and before OS filesystem searchers. Multiple WithFS options are
// searched in registration order. Requires LibPackage or LibPackageSafe to be enabled.
func WithFS(fsys fs.FS) Option {
	return Option{kind: optionFS, val: fsys}
}

// WithNoEnv ignores LUA_PATH/LUA_CPATH environment variables (equivalent to lua -E).
func WithNoEnv() Option {
	return Option{kind: optionNoEnv}
}

// WithLibs selects which Lua 5.5.1 standard libraries are opened in the State or Template
// (defaults to LibAll when omitted). Combine library flags with bitwise OR, e.g.
// WithLibs(LibSafe | LibPackageSafe) for a sandbox with require() over Preload/WithFS.
func WithLibs(mask LibMask) Option {
	return Option{kind: optionLibs, u32: uint32(mask)}
}

// WithPreloadLibs registers lazy loaders for the selected Lua 5.5.1 standard libraries into
// package.preload without populating globals, mirroring the preload bitmask of PUC-Rio Lua 5.5's
// luaL_openselectedlibs(L, load, preload). Libraries already opened via WithLibs are skipped,
// and explicit WithPreload entries override WithPreloadLibs for the same module name.
func WithPreloadLibs(mask LibMask) Option {
	return Option{kind: optionPreloadLibs, u32: uint32(mask)}
}

// WithPreload registers a Go module loader into package.preload[name] on the created
// State or Template so Lua require(name) loads it lazily. May be passed multiple times.
func WithPreload(name string, loader GoFunc) Option {
	return Option{kind: optionPreload, str: name, val: loader}
}

// WithJIT opts this State into the optional native JIT execution tier on supported
// platforms (arm64/amd64 on macOS, Linux, and Windows). When omitted, States run strictly
// on the default noJIT interpreter with zero JIT memory or dispatch overhead. On
// unsupported platforms, -tags moeluanojit builds, or OS sandboxes that deny PROT_EXEC,
// WithJIT gracefully falls back to the interpreter.
func WithJIT() Option {
	return Option{kind: optionJIT}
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

func applyStateIOConfig(raw *vm.State, cfg *stateConfig) {
	if cfg.hasIn {
		raw.SetInput(cfg.in)
	}
	if cfg.out != nil {
		raw.SetOutput(cfg.out)
	}
	if cfg.hasErrOut {
		raw.SetErrOutput(cfg.errOut)
	}
	if cfg.hasWarnings {
		raw.SetWarnings(cfg.warnings)
	}
	if cfg.hasWarnFn {
		raw.SetWarnFunc(cfg.warnFn)
	}
	if cfg.hasExtra {
		raw.SetHost(cfg.extra)
	}
}

func applyStateConfig(st *State, cfg *stateConfig, loadMask LibMask, openLibsNow bool) error {
	raw := st.vm
	if openLibsNow {
		if cfg.hasLibs || cfg.preloadLibs != 0 {
			if err := raw.OpenSelectedLibs(loadMask, cfg.preloadLibs); err != nil {
				return err
			}
		}
	}
	for _, fsys := range cfg.fsList {
		if err := st.AddFS(fsys); err != nil {
			return err
		}
	}
	if !openLibsNow && cfg.preloadLibs != 0 {
		// Mirror luaL_openselectedlibs(L, load, preload): libraries already opened via
		// loadMask take precedence over preloadLibs in the same construction call.
		preloadMask := cfg.preloadLibs &^ loadMask
		if loadMask&(LibPackage|LibPackageSafe) != 0 {
			preloadMask &^= LibPackage | LibPackageSafe
		}
		if preloadMask != 0 {
			if err := raw.PreloadLibs(preloadMask); err != nil {
				return err
			}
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

func applyOptions(c *stateConfig, opts []Option) {
	for _, opt := range opts {
		switch opt.kind {
		case optionInput:
			c.hasIn = true
			c.in, _ = opt.val.(io.Reader)
		case optionExtra:
			c.hasExtra = true
			c.extra = opt.val
		case optionSeed:
			c.hasSeed = true
			c.seed = opt.u32
		case optionOutput:
			c.out, _ = opt.val.(io.Writer)
		case optionErrorOutput:
			c.hasErrOut = true
			c.errOut, _ = opt.val.(io.Writer)
		case optionWarnings:
			c.hasWarnings = true
			c.warnings = opt.flag
		case optionWarnFunc:
			c.hasWarnFn = true
			c.warnFn, _ = opt.val.(WarnFunc)
		case optionMemoryLimit:
			c.memLimit = opt.i64
		case optionMemoryResource:
			c.memRes, _ = opt.val.(MemoryResource)
		case optionFS:
			fsys, _ := opt.val.(fs.FS)
			c.fsList = append(c.fsList, fsys)
		case optionNoEnv:
			c.noEnv = true
		case optionLibs:
			c.hasLibs = true
			c.libs = LibMask(opt.u32)
		case optionPreloadLibs:
			c.preloadLibs |= LibMask(opt.u32)
		case optionPreload:
			loader, _ := opt.val.(GoFunc)
			c.preloads = append(c.preloads, preloadSpec{name: opt.str, loader: loader})
		case optionJIT:
			c.jit = true
		}
	}
}

// New creates a new Lua 5.5.1 State cloned rapidly from a compacted stdlib template.
// By default all standard libraries (LibAll) are opened; pass WithLibs to select a subset.
// Any WithMemoryLimit cap is enforced across per-State clone allocations and option setup;
// on failure any partially initialized State is closed before returning the error.
func New(opts ...Option) (*State, error) {
	var cfgBuf stateConfig
	var cfg *stateConfig
	if len(opts) > 0 {
		applyOptions(&cfgBuf, opts)
		cfg = &cfgBuf
	}
	mask := LibAll
	var noEnv bool
	var memLimit int64
	var memRes MemoryResource
	var seed uint32
	var hasSeed bool
	if cfg != nil {
		if cfg.hasLibs {
			mask = cfg.libs
		}
		noEnv, memLimit, memRes, seed, hasSeed = cfg.noEnv, cfg.memLimit, cfg.memRes, cfg.seed, cfg.hasSeed
	}
	raw, err := vm.NewStateDetachedWithLibs(mask, memLimit, memRes, seed, hasSeed)
	if err != nil {
		return nil, err
	}
	st := &State{vm: raw}
	bindState(raw, st)
	if cfg != nil {
		applyStateIOConfig(raw, cfg)
	}
	if err := raw.InitCloneEnv(noEnv); err != nil {
		st.Close()
		return nil, err
	}
	if cfg != nil {
		if err := applyStateConfig(st, cfg, mask, false); err != nil {
			st.Close()
			return nil, err
		}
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
	var cfgBuf stateConfig
	var cfg *stateConfig
	if len(opts) > 0 {
		applyOptions(&cfgBuf, opts)
		cfg = &cfgBuf
	}
	mask := LibAll
	var noEnv bool
	var memLimit int64
	var memRes MemoryResource
	var seed uint32
	var hasSeed bool
	if cfg != nil {
		if cfg.hasLibs {
			mask = cfg.libs
		}
		noEnv, memLimit, memRes, seed, hasSeed = cfg.noEnv, cfg.memLimit, cfg.memRes, cfg.seed, cfg.hasSeed
	}
	rawTmpl, err := vm.BuildTemplateWithSeed(mask, memLimit, memRes, seed, hasSeed, func(raw *vm.State) error {
		st := &State{vm: raw}
		bindState(raw, st)
		if cfg != nil {
			applyStateIOConfig(raw, cfg)
		}
		if noEnv {
			if err := raw.SetNoEnv(); err != nil {
				return err
			}
		} else if setup != nil {
			if err := raw.ApplyPackageEnv(); err != nil {
				return err
			}
		}
		if cfg != nil {
			if err := applyStateConfig(st, cfg, mask, false); err != nil {
				return err
			}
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
// WithWarnings, WithWarnFunc, WithNoEnv, WithFS, WithPreloadLibs, WithPreload, and optional
// additional WithLibs) are applied to the newly cloned State. WithMemoryLimit counts
// per-State private clone allocations and option setup while excluding shared frozen Template
// data. On failure any partially initialized State is closed before returning the error.
// Safe to call concurrently.
func (t *Template) NewState(opts ...Option) (*State, error) {
	if t == nil || t.raw == nil {
		return nil, fmt.Errorf("moelua: nil template")
	}
	var cfgBuf stateConfig
	var cfg *stateConfig
	if len(opts) > 0 {
		applyOptions(&cfgBuf, opts)
		cfg = &cfgBuf
	}
	var noEnv bool
	var memLimit int64
	var memRes MemoryResource
	var seed uint32
	var hasSeed bool
	if cfg != nil {
		noEnv, memLimit, memRes, seed, hasSeed = cfg.noEnv, cfg.memLimit, cfg.memRes, cfg.seed, cfg.hasSeed
	}
	raw, err := t.raw.CloneDetachedWithSeed(memLimit, memRes, seed, hasSeed)
	if err != nil {
		return nil, err
	}
	st := &State{vm: raw}
	bindState(raw, st)
	if cfg != nil {
		applyStateIOConfig(raw, cfg)
	}
	// Bind before the environment step: a registry LUA_NOENV metamethod may call into Go.
	if err := raw.InitCloneEnv(noEnv); err != nil {
		st.Close()
		return nil, err
	}
	if cfg != nil {
		var loadMask LibMask
		if cfg.hasLibs {
			loadMask = cfg.libs
		}
		if err := applyStateConfig(st, cfg, loadMask, true); err != nil {
			st.Close()
			return nil, err
		}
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

// IsClosed reports whether s is nil or has been closed.
func (s *State) IsClosed() bool {
	return !s.ready() || s.vm.IsClosed()
}

// SetExtra attaches an arbitrary Go host context value to s (analogous to PUC-Rio
// lua_getextraspace). Passing nil clears the attached value.
func (s *State) SetExtra(v any) {
	if s.ready() {
		s.vm.SetHost(v)
	}
}

// Extra returns the Go host context value attached via WithExtra or SetExtra if present
// and assignable to T (analogous to PUC-Rio lua_getextraspace).
func (s *State) Extra[T any]() (T, bool) {
	var zero T
	if !s.ready() {
		return zero, false
	}
	return s.vm.Host[T]()
}

// SetInterruptFlag binds an atomic interrupt flag polled by the Lua interpreter loop
// (pass nil to clear). Setting the flag to true interrupts running Lua code with an
// "interrupted!" error at the next safe execution point.
func (s *State) SetInterruptFlag(flag *atomic.Bool) {
	if s.ready() {
		s.vm.SetInterruptFlag(flag)
	}
}

// InChildExec reports whether s is currently waiting on a child process spawned by
// os.execute (used by interactive signal handlers to avoid interrupting the parent while
// a child owns the foreground terminal).
func (s *State) InChildExec() bool {
	if !s.ready() {
		return false
	}
	return s.vm.InChildExec()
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

// SetInput redirects io.stdin, default io.read/io.lines, loadfile() from stdin,
// debug.debug(), and StdinReader/ReadStdinLine to r. Passing nil restores os.Stdin.
// Child processes (os.execute, io.popen) inherit r directly when r is an *os.File;
// non-*os.File Go io.Reader values use /dev/null for child stdin to avoid deadlocks,
// concurrent reader races, and pre-draining host streams.
func (s *State) SetInput(r io.Reader) {
	if s.ready() {
		s.vm.SetInput(r)
	}
}

// StdinReader returns the buffered io.Reader backing s's original io.stdin stream so
// streaming loaders (such as LoadReader with WithLoadFileHeader for `moelua -`) share
// buffering with earlier io.read calls without draining stdin ahead of time. Works even
// when LibIO has not been opened.
func (s *State) StdinReader() io.Reader {
	if !s.ready() {
		return strings.NewReader("")
	}
	return s.vm.StdinReader()
}

// ReadStdinLine reads one line from s's original io.stdin buffered reader (used by REPLs
// so interactive input shares buffering with io.stdin without being redirected when Lua
// calls io.input(file)).
func (s *State) ReadStdinLine() (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	return s.vm.ReadStdinLine()
}

// SetOutput redirects print() output.
func (s *State) SetOutput(w io.Writer) {
	if s.ready() {
		s.vm.SetOutput(w)
	}
}

// SetErrorOutput redirects default warning, debug.debug(), and child-process stderr output.
// Passing nil silences default error output via io.Discard (without disabling a custom WarnFunc).
func (s *State) SetErrorOutput(w io.Writer) {
	if s.ready() {
		s.vm.SetErrOutput(w)
	}
}

// SetWarnings enables or disables the default Lua warning handler (sharing the same on/off
// state as Lua warn("@on") / warn("@off")).
func (s *State) SetWarnings(on bool) {
	if s.ready() {
		s.vm.SetWarnings(on)
	}
}

// SetWarnFunc installs a custom Lua warning callback (analogous to PUC-Rio lua_setwarnf).
// When fn is non-nil, fn receives every (msg, toCont) fragment directly (including "@on"/
// "@off" control messages) without invoking the default warning handler. Passing nil clears
// the custom callback and restores the default warning handler (resetting any pending
// continuation state while keeping the default @on/@off setting); to silence all warnings
// regardless of "@on", install a no-op WarnFunc (SetErrorOutput(nil) silences only default output).
func (s *State) SetWarnFunc(fn WarnFunc) {
	if s.ready() {
		s.vm.SetWarnFunc(fn)
	}
}

// Warning emits a Lua warning fragment (matching PUC-Rio lua_warning). When toCont is true,
// the message is continued by the next Warning / Lua warn() call.
func (s *State) Warning(msg string, toCont bool) {
	if s.ready() {
		s.vm.Warning(msg, toCont)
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

// Preload registers a Go module loader into package.preload[name] using normal table
// access so Lua require(name) invokes loader lazily and caches its result in
// package.loaded[name]. Passing a nil loader removes any existing preload entry for name.
func (s *State) Preload(name string, loader GoFunc) error {
	if !s.ready() {
		return ErrStateClosed
	}
	var nf *vm.NativeFunc
	if loader != nil {
		nf = newNativeGoFunc(name, loader)
	}
	return s.vm.SetPreload(name, nf)
}

// OpenLibs opens the selected Lua 5.5.1 standard libraries on s via unified luaL_requiref
// module registration semantics, mirroring the load bitmask of PUC-Rio Lua 5.5's
// luaL_openselectedlibs. Repeated calls honor registry/_LOADED/_G metamethods and
// restore deleted bindings.
func (s *State) OpenLibs(mask LibMask) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.OpenSelectedLibs(mask, 0)
}

// PreloadLibs registers lazy loaders for the selected Lua 5.5.1 standard libraries into
// package.preload via normal table access without populating globals, mirroring
// luaL_openselectedlibs(L, 0, mask). Repeated calls restore deleted preload entries.
func (s *State) PreloadLibs(mask LibMask) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.PreloadLibs(mask)
}

// RequireLib mirrors PUC-Rio Lua 5.5's luaL_requiref: reads registry._LOADED[name] via
// normal table access; if falsy, invokes loader(s, [String(name)]) for a single result,
// stores that exact result (preserving nil/false) back into the pre-call _LOADED table,
// and optionally assigns _G[name] via normal table access when global is true.
func (s *State) RequireLib(name string, loader GoFunc, global bool) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if loader == nil {
		return vm.NilValue(), fmt.Errorf("moelua: RequireLib %q requires a non-nil loader", name)
	}
	return s.vm.RequireLibOwner(name, loader, global)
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
	p, err := bytecode.Undump(binary, nil)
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
	return bytecode.DumpTo(w, c.proto, strip, nil)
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

// Type identifies a Lua 5.5.1 basic value type (matching lua.h LUA_T*).
type Type = vm.Type

const (
	TypeNil           Type = vm.TypeNil           // LUA_TNIL
	TypeBoolean       Type = vm.TypeBoolean       // LUA_TBOOLEAN
	TypeLightUserdata Type = vm.TypeLightUserdata // LUA_TLIGHTUSERDATA
	TypeNumber        Type = vm.TypeNumber        // LUA_TNUMBER
	TypeString        Type = vm.TypeString        // LUA_TSTRING
	TypeTable         Type = vm.TypeTable         // LUA_TTABLE
	TypeFunction      Type = vm.TypeFunction      // LUA_TFUNCTION
	TypeUserdata      Type = vm.TypeUserdata      // LUA_TUSERDATA
	TypeThread        Type = vm.TypeThread        // LUA_TTHREAD
)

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

// NewUserdata creates a full Lua userdata carrying arbitrary Go data and nUValues Lua
// user value slots (initialized to nil), analogous to PUC-Rio lua_newuserdatauv.
// Pass nUValues == 0 when no Lua user value slots are needed.
// Returns an error if s is closed, nUValues is outside PUC-Rio's valid range [0, 32766]
// (0 <= nuvalue < SHRT_MAX), or allocation exceeds the State's memory limit or MemoryResource.
func (s *State) NewUserdata(data any, nUValues int) (Value, error) {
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
	u, err := s.NewUserdata(data, 0)
	if err != nil {
		return vm.NilValue(), err
	}
	if mt != nil {
		if err := s.vm.PinTemp(u); err != nil {
			return vm.NilValue(), err
		}
		if err := s.vm.SetMetatableOf(u, mt.raw); err != nil {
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
	return s.vm.SetMetatableOf(v, rawMT)
}

// NewMetatable creates and registers a named metatable in the Lua registry (analogous to
// luaL_newmetatable) using normal metamethod-aware registry access. If a table is already
// registered under name, it returns (existing, false, nil). If registry[name] holds a
// non-nil, non-table value (including false), it preserves the existing value and returns a
// name-conflict error. Otherwise it allocates a new table with __name = name, stores it in
// the registry, and returns (mt, true, nil).
func (s *State) NewMetatable(name string) (*Table, bool, error) {
	if !s.ready() {
		return nil, false, ErrStateClosed
	}
	mt, created, err := s.vm.NewMetatable(name)
	if err != nil {
		return nil, false, err
	}
	return &Table{state: s, raw: mt}, created, nil
}

// GetMetatableByName retrieves a named metatable previously created with NewMetatable
// via normal metamethod-aware registry access (analogous to luaL_getmetatable).
// Returns (nil, nil) if none exists or registry[name] is not a table.
func (s *State) GetMetatableByName(name string) (*Table, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	raw, err := s.vm.GetMetatableByName(name)
	if err != nil || raw == nil {
		return nil, err
	}
	return &Table{state: s, raw: raw}, nil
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

// Traceback returns a Lua 5.5.1 formatted stack traceback for th (or the active thread when
// th is nil), analogous to luaL_traceback(L, L1, msg, level). Returns ErrStateClosed if s or
// th is closed, an ownership error if th belongs to another State, or any Lua error raised
// by registry.__index while resolving global function names.
func (s *State) Traceback(th *Thread, msg string, level int) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	var rawTh *vm.Thread
	if th != nil {
		if !th.ready() {
			return "", ErrStateClosed
		}
		if th.state != s {
			return "", fmt.Errorf("moelua: thread belongs to another State")
		}
		rawTh = th.raw
	}
	return s.vm.Traceback(rawTh, msg, msg != "", level)
}

// TestUserdata verifies that v is a full host userdata whose metatable matches the
// registry metatable named name (via normal metamethod-aware registry access) and whose
// Go payload is assignable to T. When T is any, a matching full host userdata whose Go
// payload is nil returns (nil, true, nil), distinguishing nil payload from metatable
// mismatch, non-userdata (including light userdata), or VM-internal userdata.
func (s *State) TestUserdata[T any](v Value, name string) (T, bool, error) {
	var zero T
	if !s.ready() {
		return zero, false, ErrStateClosed
	}
	u := s.vm.AsUserdata(v)
	uMeta := s.vm.UserdataMeta(u)
	if uMeta == nil {
		return zero, false, nil
	}
	match, err := s.vm.MatchMetatableByName(v, uMeta, name)
	if err != nil || !match {
		return zero, false, err
	}
	val, ok := s.vm.UserdataData[T](u)
	return val, ok, nil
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

// PinTempMark returns the current depth of s's transient GC root stack.
// Pair with UnpinTemp(mark) to release temporary roots pushed via PinTemp.
func (s *State) PinTempMark() int {
	if !s.ready() {
		return 0
	}
	return s.vm.PinTempMark()
}

// PinTemp pushes one or more GC-managed Values onto s's linear transient root stack
// atomically so an emergency GC triggered while growing the stack still traces every
// operand. Non-GC immediate values (nil, bool, int, float, light userdata, frozen strings)
// are skipped. Always pair with PinTempMark and defer UnpinTemp(mark).
func (s *State) PinTemp(vals ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.PinTemp(vals...)
}

// UnpinTemp restores s's transient GC root stack to mark.
func (s *State) UnpinTemp(mark int) {
	if s.ready() {
		s.vm.UnpinTemp(mark)
	}
}

// ReserveTempRoots pre-allocates capacity for at least extra additional transient GC roots
// above the current depth so loops pushing temporary roots avoid repeated Arena spill churn
// and pre-flight memory checks. Reserved capacity stays warm across nested UnpinTemp calls;
// pass extra <= 0 to release the reservation and shrink back when depth permits.
func (s *State) ReserveTempRoots(extra int) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.ReserveTempRoots(extra)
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

type loadOptionKind uint8

const (
	loadOptionMode loadOptionKind = iota + 1
	loadOptionEnv
	loadOptionFileHeader
)

// LoadOption configures State chunk loading (Load, LoadBytes, LoadString, LoadReader, LoadFile,
// DoBytes, DoReader, DoFile).
type LoadOption struct {
	kind loadOptionKind
	mode string
	env  Value
}

// WithLoadMode restricts accepted chunk formats (matching PUC-Rio lua_load / luaL_loadbufferx):
// "t" accepts text source only, "b" accepts binary chunks only, "bt" accepts both (default),
// and "B" (e.g. "B", "Bt") enables Lua 5.5 fixed-buffer binary loading on LoadBytes, LoadString,
// and DoBytes where the backing bytes remain immutable for the lifetime of loaded closures and
// values. Passing an explicit empty string "" rejects both text and binary chunks.
func WithLoadMode(mode string) LoadOption {
	return LoadOption{kind: loadOptionMode, mode: mode}
}

// WithLoadEnv binds env as the loaded chunk's first upvalue (_ENV) instead of the State's global
// table (matching Lua 5.5.1 load / loadfile env). Any Lua Value is valid, including Nil().
// Ignored when a loaded binary function has zero upvalues.
func WithLoadEnv(env Value) LoadOption {
	return LoadOption{kind: loadOptionEnv, env: env}
}

// WithLoadFileHeader configures LoadReader and DoReader to strip an optional UTF-8 BOM and
// initial '#' comment line before parsing or undumping (matching PUC-Rio lauxlib.c:luaL_loadfilex
// on an open stream or stdin). LoadFile and DoFile always strip file headers regardless of this option.
func WithLoadFileHeader() LoadOption {
	return LoadOption{kind: loadOptionFileHeader}
}

func applyLoadOptions(opts []LoadOption) vm.LoadOptions {
	var cfg vm.LoadOptions
	for _, opt := range opts {
		switch opt.kind {
		case loadOptionMode:
			cfg.Mode = opt.mode
			cfg.HasMode = true
		case loadOptionEnv:
			cfg.Env = opt.env
			cfg.HasEnv = true
		case loadOptionFileHeader:
			cfg.StripHeader = true
		}
	}
	return cfg
}

var nilValue = vm.NilValue()

func (s *State) finishLoad(v Value, err error) (Value, error) {
	if err == nil {
		if err = s.vm.GCCheckHostVal(v); err == nil {
			return v, nil
		}
	}
	return nilValue, err
}

// Load instantiates an immutable *Chunk as a Lua closure bound to this State's _ENV
// (or a custom environment via WithLoadEnv). WithLoadMode is rejected because a *Chunk
// has already been parsed or undumped.
func (s *State) Load(chunk *Chunk, opts ...LoadOption) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if chunk == nil || chunk.proto == nil {
		return vm.NilValue(), fmt.Errorf("moelua: nil chunk")
	}
	var (
		cl  *vm.Closure
		err error
	)
	if len(opts) == 0 {
		cl, err = s.vm.Load(chunk.proto)
	} else {
		cfg := applyLoadOptions(opts)
		if cfg.HasMode {
			return vm.NilValue(), fmt.Errorf("moelua: WithLoadMode is not supported on pre-compiled *Chunk")
		}
		if cfg.StripHeader {
			return vm.NilValue(), fmt.Errorf("moelua: WithLoadFileHeader is not supported on pre-compiled *Chunk")
		}
		if cfg.HasEnv {
			cl, err = s.vm.LoadWithEnv(chunk.proto, cfg.Env)
		} else {
			cl, err = s.vm.Load(chunk.proto)
		}
	}
	if err != nil {
		return vm.NilValue(), err
	}
	return s.finishLoad(vm.ClosureValue(cl), nil)
}

// LoadBytes loads a Lua 5.5.1 text or binary chunk from raw bytes without stripping UTF-8 BOM
// or leading '#' comment lines (matching PUC-Rio luaL_loadbufferx). Use WithLoadMode to restrict
// formats (including Lua 5.5 fixed-buffer "B" mode where data must remain immutable for the
// lifetime of loaded closures and values) and WithLoadEnv to bind a custom _ENV.
func (s *State) LoadBytes(chunkName string, data []byte, opts ...LoadOption) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if len(opts) == 0 {
		return s.finishLoad(s.vm.LoadChunk(data, chunkName))
	}
	return s.finishLoad(s.vm.LoadChunk(data, chunkName, applyLoadOptions(opts)))
}

// LoadString loads a Lua 5.5.1 text or binary chunk from src without stripping UTF-8 BOM
// or leading '#' comment lines (matching PUC-Rio luaL_loadbufferx). Supports WithLoadMode
// (including fixed-buffer "B" mode over immutable Go string memory) and WithLoadEnv.
func (s *State) LoadString(chunkName, src string, opts ...LoadOption) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if len(opts) == 0 {
		return s.finishLoad(s.vm.LoadChunkString(src, chunkName))
	}
	return s.finishLoad(s.vm.LoadChunkString(src, chunkName, applyLoadOptions(opts)))
}

// LoadReader streams a Lua 5.5.1 text or binary chunk from r without stripping UTF-8 BOM
// or leading '#' comment lines by default (matching PUC-Rio lua_load). Pass WithLoadFileHeader()
// to strip an optional UTF-8 BOM and initial '#' comment line (matching lauxlib.c:luaL_loadfilex
// on an open stream or stdin), WithLoadMode to restrict formats, and WithLoadEnv to bind a
// custom _ENV.
func (s *State) LoadReader(chunkName string, r io.Reader, opts ...LoadOption) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if len(opts) == 0 {
		return s.finishLoad(s.vm.LoadChunkReader(r, chunkName))
	}
	return s.finishLoad(s.vm.LoadChunkReader(r, chunkName, applyLoadOptions(opts)))
}

// LoadFile opens and streams a Lua 5.5.1 text or binary file, stripping an optional UTF-8 BOM
// and initial '#' comment line (matching PUC-Rio lauxlib.c:luaL_loadfilex). Use WithLoadMode
// to restrict formats and WithLoadEnv to bind a custom _ENV.
func (s *State) LoadFile(path string, opts ...LoadOption) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if len(opts) == 0 {
		return s.finishLoad(s.vm.LoadFile(path))
	}
	return s.finishLoad(s.vm.LoadFile(path, applyLoadOptions(opts)))
}

// Dump serializes any Lua function Value fn into PUC-Rio Lua 5.5.1 binary bytecode format
// (matching PUC-Rio lua_dump). If strip is true, debug info is omitted. Returns an error if
// s is closed or fn is not a Lua function.
func (s *State) Dump(fn Value, strip bool) ([]byte, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.Dump(fn, strip)
}

// DumpTo streams any Lua function Value fn in PUC-Rio Lua 5.5.1 binary bytecode format directly
// to w (matching PUC-Rio lua_dump). If strip is true, debug info is omitted. Returns an error
// if s is closed, w is nil, or fn is not a Lua function.
func (s *State) DumpTo(w io.Writer, fn Value, strip bool) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.DumpTo(w, fn, strip)
}

// ToString returns a safe Go string copy of a Lua string Value, or ("", false) if v is not a string
// or s is closed. Copying guarantees the returned Go string remains valid after Lua GC or State.Close.
func (s *State) ToString(v Value) (string, bool) {
	if !s.ready() || !v.IsString() {
		return "", false
	}
	return strings.Clone(s.vm.StringData(s.vm.AsString(v))), true
}

// StringView returns a zero-copy read-only Go string view into a Lua string Value's backing
// bytes, or ("", false) if v is not a string or s is closed.
//
// Lifetime: the returned string aliases Arena-managed memory and is valid ONLY while v
// remains live (reachable in Lua or pinned) and s remains open. Do not retain it past a GC
// cycle that could collect v or past State.Close(); use ToString when an owned copy is needed.
func (s *State) StringView(v Value) (string, bool) {
	if !s.ready() || !v.IsString() {
		return "", false
	}
	return s.vm.StringData(s.vm.AsString(v)), true
}

// NumberToString formats a Lua number (int or float) into its canonical Lua 5.5.1 string
// representation without mutating any value or converting numeric strings (analogous to
// PUC-Rio lua_numbertocstring). Returns ("", false) for non-numbers.
func (s *State) NumberToString(v Value) (string, bool) {
	if !s.ready() {
		return "", false
	}
	return s.vm.NumberToString(v)
}

// RawLen returns the raw length of v without invoking __len metamethods (analogous to
// PUC-Rio lua_rawlen): byte length for strings, raw sequence length for tables, and 0 for
// all other types (including Go-managed userdata) or a closed State.
func (s *State) RawLen(v Value) int64 {
	if !s.ready() {
		return 0
	}
	return s.vm.RawLen(v)
}

// Pointer returns an opaque non-zero identifier for reference/collectable Lua values
// (tables, functions, threads, full/light userdata, strings) and 0 for nil, booleans,
// numbers, or a closed State (analogous to PUC-Rio lua_topointer).
func (s *State) Pointer(v Value) uintptr {
	if !s.ready() {
		return 0
	}
	return s.vm.ValuePointer(v)
}

// FormatError formats an error returned by MoeLua (including *LuaError carrying non-string
// Lua Values) into a readable string.
func (s *State) FormatError(err error) string {
	if err == nil {
		return ""
	}
	if !s.ready() {
		return err.Error()
	}
	return s.vm.FormatError(err)
}

// Buffer is a memory-accounted incremental Lua string builder backed by the VM's
// luaL_Buffer box lifecycle (analogous to PUC-Rio lauxlib.h luaL_Buffer).
// It implements io.Writer, io.StringWriter, io.ByteWriter, and io.Closer.
type Buffer = vm.Buffer

// NewBuffer creates a new incremental Lua string Buffer bound to s (analogous to
// luaL_buffinit / luaL_buffinitsize). When size is provided (extra elements beyond the
// first are ignored), the buffer is pre-sized for size[0] bytes and spills immediately
// into a budgeted _UBOX* box if size[0] exceeds 1024 B; otherwise it starts unboxed inline.
func (s *State) NewBuffer(size ...int) (*Buffer, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.NewBuffer(size...)
}

// Gsub returns a Lua string Value with every non-overlapping literal occurrence of pattern
// in str replaced by repl (analogous to PUC-Rio luaL_gsub). When pattern is empty, str is
// returned verbatim.
func (s *State) Gsub(str, pattern, repl string) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.Gsub(str, pattern, repl)
}

// FileResult formats an OS/file operation result using Lua 5.5.1's standard io/os return
// convention (analogous to PUC-Rio luaL_fileresult): [true] when err == nil, or
// [nil, msg, errno] when err != nil.
func (s *State) FileResult(err error, filename string) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.FileResult(err, filename)
}

// ExecResult formats a process execution result using Lua 5.5.1's standard os.execute /
// pclose return convention (analogous to PUC-Rio luaL_execresult): [true, "exit", 0] on
// success, [nil, "exit"|"signal", code] for *exec.ExitError, or [nil, msg, errno] for
// OS spawn errors.
func (s *State) ExecResult(err error) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	return s.vm.ExecResult(err)
}

// GetSubTable ensures obj[name] holds a table using metamethod-aware access (analogous to
// PUC-Rio luaL_getsubtable). If obj[name] is already a table, it returns (tbl, true, nil);
// otherwise it allocates a new empty table, assigns obj[name] = tbl, and returns
// (tbl, false, nil).
func (s *State) GetSubTable(obj Value, name string) (*Table, bool, error) {
	if !s.ready() {
		return nil, false, ErrStateClosed
	}
	raw, existed, err := s.vm.GetSubTable(obj, name)
	if err != nil {
		return nil, false, err
	}
	return &Table{state: s, raw: raw}, existed, nil
}

// FuncReg describes one entry for State.SetFuncs (analogous to PUC-Rio luaL_Reg).
// Populate either Fn or Fn1 (not both). Leaving both nil assigns false as a placeholder
// value (matching luaL_setfuncs with l->func == NULL).
type FuncReg struct {
	Name string
	Fn   GoFunc
	Fn1  GoFunc1
}

// SetFuncs registers every entry in funcs into t using metamethod-aware field assignment,
// binding upvals as shared Lua upvalues on each non-nil function (analogous to PUC-Rio
// luaL_setfuncs).
func (s *State) SetFuncs(t *Table, funcs []FuncReg, upvals ...Value) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if !t.ready() {
		return ErrStateClosed
	}
	if t.state != s {
		return fmt.Errorf("moelua: table belongs to another State")
	}
	regs := make([]vm.NativeReg, len(funcs))
	for i, f := range funcs {
		if f.Fn != nil && f.Fn1 != nil {
			return fmt.Errorf("moelua: FuncReg %q cannot set both Fn and Fn1", f.Name)
		}
		var nf *vm.NativeFunc
		if f.Fn != nil {
			nf = newNativeGoFunc(f.Name, f.Fn)
		} else if f.Fn1 != nil {
			fn1 := f.Fn1
			nf = &vm.NativeFunc{
				Name:        f.Name,
				Collectable: true,
				FastFn: func(raw *vm.State, args []vm.Value) (vm.Value, error) {
					return fn1(wrapVMState(raw), args)
				},
			}
		}
		regs[i] = vm.NativeReg{Name: f.Name, Fn: nf}
	}
	return s.vm.SetFuncs(t.raw, regs, upvals...)
}

// Unprotected exposes metamethod-invoking host operations that propagate Lua errors
// directly to an enclosing CallProtected boundary without prematurely closing <close>
// variables (matching PUC-Rio lua_getglobal, lua_setglobal, lua_len, luaL_tolstring,
// luaL_callmeta, and luaL_traceback inside a protected C entry such as pmain or a
// MessageHandler). Callers must return any non-nil error directly to the enclosing
// protected call without continuing Lua execution.
type Unprotected struct {
	state *State
}

// Unprotected returns an unprotected operations view for callbacks running inside
// CallProtected that propagate errors directly to the enclosing protected boundary.
func (s *State) Unprotected() Unprotected { return Unprotected{state: s} }

// GetGlobal retrieves a global honoring __index without closing pending <close> on error.
func (u Unprotected) GetGlobal(name string) (Value, error) {
	if !u.state.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return u.state.vm.Unprotected().GetGlobalMM(name)
}

// SetGlobal assigns a global honoring __newindex without closing pending <close> on error.
func (u Unprotected) SetGlobal(name string, val Value) error {
	if !u.state.ready() {
		return ErrStateClosed
	}
	return u.state.vm.Unprotected().SetGlobalMM(name, val)
}

// LenInt evaluates #v honoring __len without closing pending <close> on error.
func (u Unprotected) LenInt(v Value) (int64, error) {
	if !u.state.ready() {
		return 0, ErrStateClosed
	}
	return u.state.vm.Unprotected().TableLen(v)
}

// ToStringValue formats v into an owned Go string honoring __tostring/__name without
// closing pending <close> on error.
func (u Unprotected) ToStringValue(v Value) (string, error) {
	if !u.state.ready() {
		return "", ErrStateClosed
	}
	return u.state.vm.Unprotected().ToStringValue(v)
}

// CallToStringMeta invokes v's __tostring metamethod via a single-result unprotected call
// (matching lauxlib.c:luaL_callmeta(L, obj, "__tostring")).
func (u Unprotected) CallToStringMeta(v Value) (Value, bool, error) {
	if !u.state.ready() {
		return vm.NilValue(), false, ErrStateClosed
	}
	return u.state.vm.Unprotected().CallToStringMeta(v)
}

// Traceback builds a Lua 5.5.1 stack traceback Value for th (or the active thread when
// th is nil) without wrapping registry lookups in a host boundary (matching luaL_traceback
// invoked from a C message handler). When msg is provided (extra elements beyond the first
// are ignored), msg[0] is prepended before the traceback.
func (u Unprotected) Traceback(th *Thread, level int, msg ...string) (Value, error) {
	if !u.state.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	var rawTh *vm.Thread
	if th != nil {
		if !th.ready() {
			return vm.NilValue(), ErrStateClosed
		}
		if th.state != u.state {
			return vm.NilValue(), fmt.Errorf("moelua: thread belongs to another State")
		}
		rawTh = th.raw
	}
	if len(msg) > 0 {
		return u.state.vm.Unprotected().Traceback(rawTh, msg[0], true, level)
	}
	return u.state.vm.Unprotected().Traceback(rawTh, "", false, level)
}

// ToNumber converts a number or numeric Lua string to float64 (analogous to PUC-Rio lua_tonumberx).
func (s *State) ToNumber(v Value) (float64, bool) {
	if !s.ready() {
		return 0, false
	}
	return s.vm.ToNumber(v)
}

// ToInteger converts a number or numeric Lua string to an exact int64 (analogous to PUC-Rio lua_tointegerx).
func (s *State) ToInteger(v Value) (int64, bool) {
	if !s.ready() {
		return 0, false
	}
	return s.vm.ToInteger(v)
}

// StringToNumber parses str as a Lua 5.5.1 numeral into an integer or float Value
// (analogous to PUC-Rio lua_stringtonumber).
func (s *State) StringToNumber(str string) (Value, bool) {
	if !s.ready() {
		return vm.NilValue(), false
	}
	return s.vm.StringToNumber(str)
}

// ToStringValue converts v to an owned Go string honoring __tostring / __name metamethods
// (analogous to PUC-Rio luaL_tolstring). Returned strings are cloned copies independent of
// Lua GC, external string release, or State.Close.
func (s *State) ToStringValue(v Value) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	return s.vm.ToStringValue(v)
}

// ObjTypeName returns Lua 5.5.1's human-readable type name for v, honoring mt.__name
// and reporting "light userdata" for light userdata (analogous to lauxlib.c luaL_typeerror).
// Returns "" if s is closed.
func (s *State) ObjTypeName(v Value) string {
	if !s.ready() {
		return ""
	}
	return strings.Clone(s.vm.ObjTypeName(v))
}

// Where returns the Lua source location prefix ("short_src:line: ") for call frame level,
// or "" if unavailable or s is closed (analogous to PUC-Rio luaL_where).
func (s *State) Where(level int) string {
	if !s.ready() {
		return ""
	}
	return s.vm.Where(level)
}

// Errorf formats a Lua runtime error prefixed with Where(1) using Go fmt.Sprintf
// (preserving embedded NUL bytes in Go string arguments, unlike C luaL_error's
// NUL-terminated %s) and interns it as a *LuaError.
func (s *State) Errorf(format string, args ...any) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.Errorf(format, args...)
}

// ArgError raises a standard Lua 5.5.1 argument error for 1-based argument arg
// (analogous to PUC-Rio luaL_argerror).
func (s *State) ArgError(arg int, msg string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.ArgError(arg, msg)
}

// TypeError raises a standard Lua 5.5.1 type error for 1-based argument arg in args
// expecting expected (analogous to PUC-Rio luaL_typeerror).
func (s *State) TypeError(args []Value, arg int, expected string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.TypeError(args, arg, expected)
}

// CheckAny verifies that 1-based argument arg is present in args (even if nil) and returns
// its live Value, or raises "value expected" (analogous to PUC-Rio luaL_checkany).
func (s *State) CheckAny(args []Value, arg int) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.CheckAny(args, arg)
}

// CheckType verifies that 1-based argument arg in args has basic Lua type typ and returns
// its live Value (analogous to PUC-Rio luaL_checktype).
func (s *State) CheckType(args []Value, arg int, typ Type) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	return s.vm.CheckType(args, arg, typ)
}

// CheckNumber verifies that 1-based argument arg in args is a number or numeric string and
// returns it as float64 (analogous to PUC-Rio luaL_checknumber).
func (s *State) CheckNumber(args []Value, arg int) (float64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.CheckNumber(args, arg)
}

// OptNumber returns def if 1-based argument arg in args is absent or nil; otherwise behaves
// like CheckNumber (analogous to PUC-Rio luaL_optnumber).
func (s *State) OptNumber(args []Value, arg int, def float64) (float64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.OptNumber(args, arg, def)
}

// CheckInteger verifies that 1-based argument arg in args is an integer or converts to an
// exact int64 (analogous to PUC-Rio luaL_checkinteger).
func (s *State) CheckInteger(args []Value, arg int) (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.CheckInteger(args, arg)
}

// OptInteger returns def if 1-based argument arg in args is absent or nil; otherwise behaves
// like CheckInteger (analogous to PUC-Rio luaL_optinteger).
func (s *State) OptInteger(args []Value, arg int, def int64) (int64, error) {
	if !s.ready() {
		return 0, ErrStateClosed
	}
	return s.vm.OptInteger(args, arg, def)
}

// CheckString verifies that 1-based argument arg in args is a string or number (coercing
// numbers into Lua strings on the active frame slot per lua_tolstring) and returns an owned
// Go string copy (analogous to PUC-Rio luaL_checklstring).
func (s *State) CheckString(args []Value, arg int) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	return s.vm.CheckString(args, arg)
}

// OptString returns def if 1-based argument arg in args is absent or nil; otherwise behaves
// like CheckString (analogous to PUC-Rio luaL_optlstring).
func (s *State) OptString(args []Value, arg int, def string) (string, error) {
	if !s.ready() {
		return "", ErrStateClosed
	}
	return s.vm.OptString(args, arg, def)
}

// CheckOption checks that 1-based argument arg in args is a string (or number) matching an
// element of options (up to first NUL byte per C strcmp) and returns its 0-based index
// (analogous to PUC-Rio luaL_checkoption with def == NULL).
func (s *State) CheckOption(args []Value, arg int, options []string) (int, error) {
	if !s.ready() {
		return -1, ErrStateClosed
	}
	return s.vm.CheckOption(args, arg, options)
}

// OptOption behaves like CheckOption, using def when 1-based argument arg is absent or nil
// (analogous to PUC-Rio luaL_checkoption with def != NULL).
func (s *State) OptOption(args []Value, arg int, def string, options []string) (int, error) {
	if !s.ready() {
		return -1, ErrStateClosed
	}
	return s.vm.OptOption(args, arg, def, options)
}

// CheckUserdata verifies that 1-based argument arg in args is a full host userdata whose
// metatable matches the registry metatable named name and whose Go payload is assignable
// to T (analogous to PUC-Rio luaL_checkudata).
func (s *State) CheckUserdata[T any](args []Value, arg int, name string) (T, error) {
	var zero T
	if !s.ready() {
		return zero, ErrStateClosed
	}
	if arg < 1 || arg > len(args) {
		return zero, s.vm.TypeError(args, arg, name)
	}
	v := s.vm.LiveArg(args, arg-1)
	val, ok, err := s.TestUserdata[T](v, name)
	if err != nil {
		return zero, err
	}
	if ok {
		return val, nil
	}
	return zero, s.vm.TypeError(args, arg, name)
}

// CheckStack ensures the active Lua thread stack has at least extra free slots above top,
// raising a stack overflow error including msg if growth fails (analogous to PUC-Rio luaL_checkstack).
func (s *State) CheckStack(extra int, msg string) error {
	if !s.ready() {
		return ErrStateClosed
	}
	return s.vm.CheckStack(int64(extra), msg)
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

// DoString compiles and executes a Lua 5.5.1 text source snippet (text-only mode "t",
// without stripping UTF-8 BOM or leading '#' lines, matching PUC-Rio luaL_loadstring).
// When name is provided (extra elements beyond the first are ignored), name[0] is used as
// the chunk name; otherwise "=(dostring)" is used.
func (s *State) DoString(src string, name ...string) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	chunkName := "=(dostring)"
	if len(name) > 0 {
		chunkName = name[0]
	}
	fn, err := s.finishLoad(s.vm.LoadChunkString(src, chunkName, vm.LoadOptions{HasMode: true, Mode: "t"}))
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoReader streams and executes a Lua 5.5.1 text or binary chunk from r without stripping
// UTF-8 BOM or leading '#' lines by default (matching PUC-Rio lua_load). Supports
// WithLoadFileHeader, WithLoadMode, and WithLoadEnv.
func (s *State) DoReader(chunkName string, r io.Reader, opts ...LoadOption) ([]Value, error) {
	fn, err := s.LoadReader(chunkName, r, opts...)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoFile streams and executes a Lua 5.5.1 source or binary file (stripping optional UTF-8 BOM
// and initial '#' comment line per luaL_loadfilex). Supports WithLoadMode and WithLoadEnv.
func (s *State) DoFile(path string, opts ...LoadOption) ([]Value, error) {
	fn, err := s.LoadFile(path, opts...)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoBytes loads and executes raw Lua text or binary bytes without stripping UTF-8 BOM or
// leading '#' lines (matching PUC-Rio luaL_loadbufferx). Supports WithLoadMode (including "B")
// and WithLoadEnv.
func (s *State) DoBytes(chunkName string, data []byte, opts ...LoadOption) ([]Value, error) {
	fn, err := s.LoadBytes(chunkName, data, opts...)
	if err != nil {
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
	return t.raw.RawSet(t.state.vm, key, val)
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
	return t.raw.RawSetInt(t.state.vm, i, val)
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
	return t.raw.RawSetStr(t.state.vm, ls, val)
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

// NewThread creates a new Lua thread (analogous to PUC-Rio lua_newthread / coroutine.create).
// When called with no arguments, it creates an empty thread with status ThreadOK and an empty
// stack (StatusString reports "dead" until executed via Thread.Call or Thread.CallProtected*).
// When fn is provided (extra elements beyond the first are ignored), fn must be a Lua or Go
// function and is pushed onto slot 0 so the thread is ready for Resume.
func (s *State) NewThread(fn ...Value) (*Thread, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	if len(fn) == 0 {
		raw, err := s.vm.NewThread()
		if err != nil {
			return nil, err
		}
		return &Thread{state: s, raw: raw}, nil
	}
	entry := fn[0]
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	if err := s.vm.PinTemp(entry); err != nil {
		return nil, err
	}
	raw, err := s.vm.NewThread(entry)
	if err != nil {
		return nil, err
	}
	return &Thread{state: s, raw: raw}, nil
}

// ThreadOf wraps a live Lua thread Value belonging to s into a *Thread handle (returns
// nil if s is closed or v is not a live thread slot in s). Callers must pass a Value
// originating from s; raw Values carry only a local ObjRef, so cross-State ownership
// checks apply to *Thread / *vm.Thread handles rather than raw Values.
func (s *State) ThreadOf(v Value) *Thread {
	if !s.ready() {
		return nil
	}
	raw := s.vm.AsThread(v)
	if raw == nil {
		return nil
	}
	return &Thread{state: s, raw: raw}
}

// Value returns the underlying Lua thread Value (Nil if th is nil or its State is closed).
func (th *Thread) Value() Value {
	if !th.ready() {
		return vm.NilValue()
	}
	return vm.ThreadValue(th.raw)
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

// Close closes a suspended, dead, or currently running non-main coroutine and executes
// any pending <close> to-be-closed variable metamethods in LIFO order (analogous to
// PUC-Rio lua_closethread / coroutine.close).
//
// When called on the currently running non-main coroutine from a Go callback, Close marks
// the coroutine for immediate self-closing, bypassing enclosing pcall/xpcall/CallProtectedK
// frames and returning an internal unwind error that should be returned directly from the
// callback; the coroutine finishes dead and its resumer observes either a clean zero-value
// return or any error raised by a __close metamethod. Closing the main thread or a normal
// (resuming) coroutine returns an error.
func (th *Thread) Close() error {
	if !th.ready() {
		return ErrStateClosed
	}
	return th.state.vm.CloseThread(th.raw)
}

// FormatValue formats any Lua Value owned by s as a Go string (matching tostring without metamethods).
// Returned strings are safely cloned copies independent of Lua GC or State.Close.
// Returns "" if s is closed.
func (s *State) FormatValue(v Value) string {
	if !s.ready() {
		return ""
	}
	return s.vm.FormatValue(v)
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
