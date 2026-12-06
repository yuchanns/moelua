package moelua

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/vm"
)

// Lua 5.5.1 version identification constants (lua.h: LUA_VERSION_*).
const (
	VersionMajor      = "5"
	VersionMinor      = "5"
	VersionRelease    = "1"
	VersionNum        = 505
	VersionReleaseNum = 50501
	Version           = "Lua 5.5"
	Release           = "Lua 5.5.1"
)

// ErrInstructionLimit is returned when Lua execution exceeds the configured
// instruction step budget (WithInstructionLimit / SetInstructionLimit).
// It cannot be caught by Lua pcall/xpcall or coroutine.resume.
var ErrInstructionLimit = vm.ErrInstructionLimit

// ErrStateClosed is returned when operations are attempted on a nil or closed State/Table/Thread.
var ErrStateClosed = errors.New("moelua: state is closed")

// ErrHookYield may be returned from a HostHookFunc during a HookLine or HookCount
// event on a yieldable coroutine to suspend execution with zero yielded values
// (matching PUC-Rio Lua 5.5.1 lua_yield(L, 0) / CIST_HOOKYIELD inside a C hook).
var ErrHookYield = vm.ErrHookYield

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

// AllocHook intercepts VM memory allocations (matching lua_Alloc / memcontrol).
// Returning false rejects the allocation, triggers an emergency GC retry, and raises ErrMem if still denied.
type AllocHook = vm.AllocHook

// PanicFunc is invoked when an unprotected Lua error occurs on a State (matching lua_atpanic).
type PanicFunc func(s *State, err error)

// LoadMode restricts whether LoadReader / LoadBytes / LoadFile / LoadStringNamed accept
// text chunks, binary chunks, or both (matching lua_load's mode argument).
type LoadMode string

const (
	LoadModeAny    LoadMode = "bt"
	LoadModeBinary LoadMode = "b"
	LoadModeText   LoadMode = "t"
)

func resolveLoadMode(mode []LoadMode) string {
	if len(mode) == 0 {
		return string(LoadModeAny)
	}
	return string(mode[0])
}

// MakeSeed generates a fresh random hash seed for string hashing (matching luaL_makeseed).
func MakeSeed() uint32 { return vm.MakeSeed() }

// State is a single-goroutine Lua 5.5.1 execution environment implementing io.Closer.
// Call Close when finished to close pending <close> variables, run remaining __gc finalizers
// in LIFO order, flush/close open files, and release Arena memory.
type State struct {
	vm      *vm.State
	atPanic PanicFunc
	closed  bool
}

var _ io.Closer = (*State)(nil)

func (s *State) ready() bool {
	return s != nil && !s.closed && s.vm != nil
}

// Version returns the Lua numeric version number (505 for Lua 5.5), matching lua_version.
func (s *State) Version() float64 {
	return float64(VersionNum)
}

// CheckVersion verifies that s is open and matches Lua 5.5 (VersionNum == 505), matching luaL_checkversion.
func (s *State) CheckVersion() error {
	if !s.ready() {
		return ErrStateClosed
	}
	if s.Version() != float64(VersionNum) {
		return fmt.Errorf("moelua: version mismatch (got %v, want %d)", s.Version(), VersionNum)
	}
	return nil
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
	allocHook   AllocHook
	warnFunc    WarnFunc
	hasWarn     bool
	seed        uint32
	hasSeed     bool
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

// WithOutput redirects Lua print() output to w.
func WithOutput(w io.Writer) Option {
	return func(c *stateConfig) { c.out = w }
}

// WithErrorOutput redirects Lua warn() output to w.
func WithErrorOutput(w io.Writer) Option {
	return func(c *stateConfig) { c.errOut = w }
}

// WithMemoryLimit sets a per-State VM-accounted memory cap in bytes (<= 0 disables the cap).
func WithMemoryLimit(bytes int64) Option {
	return func(c *stateConfig) { c.memLimit = bytes }
}

// WithAllocHook installs an allocation interceptor on the created State.
func WithAllocHook(fn AllocHook) Option {
	return func(c *stateConfig) { c.allocHook = fn }
}

// WithSeed configures a per-State string hash seed (matching lua_newstate + luaL_makeseed).
// Frozen bootstrap stdlib strings retain their process-wide seed while dynamic strings and
// table hashes on this State use seed.
func WithSeed(seed uint32) Option {
	return func(c *stateConfig) {
		c.seed = seed
		c.hasSeed = true
	}
}

// WithContext attaches a context.Context for cooperative cancellation and deadlines.
func WithContext(ctx context.Context) Option {
	return func(c *stateConfig) { c.ctx = ctx }
}

// WithInstructionLimit sets a deterministic VM instruction step budget (<= 0 disables the cap).
func WithInstructionLimit(limit int64) Option {
	return func(c *stateConfig) { c.insnLimit = limit }
}

// WithFS registers an io/fs.FS (such as embed.FS or os.DirFS) as a Lua require() module searcher.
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

// WithLibs selects which Lua 5.5.1 standard libraries are opened in the State or Template.
func WithLibs(mask LibMask) Option {
	return func(c *stateConfig) {
		c.hasLibs = true
		c.libs = mask
	}
}

// WithPreloadLibs registers lazy loaders for the selected Lua 5.5.1 standard libraries into
// package.preload without populating globals.
func WithPreloadLibs(mask LibMask) Option {
	return func(c *stateConfig) {
		c.preloadLibs |= mask
	}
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

// JITSupported reports whether the current build/platform supports the optional JIT tier.
func JITSupported() bool {
	return vm.JITSupported()
}

func wrapVMState(raw *vm.State) *State {
	if raw == nil {
		return nil
	}
	if h, ok := raw.Host[*State](); ok && h != nil {
		return h
	}
	return &State{vm: raw}
}

func applyStateConfig(st *State, cfg *stateConfig) {
	raw := st.vm
	if cfg.hasSeed {
		raw.SetSeed(cfg.seed)
	}
	if cfg.out != nil {
		raw.SetOutput(cfg.out)
	}
	if cfg.errOut != nil {
		raw.SetErrOutput(cfg.errOut)
	}
	if cfg.hasWarn {
		raw.SetWarnHook(cfg.warnFunc)
	}
	if cfg.memLimit > 0 {
		raw.SetMemoryLimit(cfg.memLimit)
	}
	if cfg.allocHook != nil {
		raw.SetAllocHook(cfg.allocHook)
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
		_ = raw.ConsumeMemErr()
	}
	for _, p := range cfg.preloads {
		_ = st.Preload(p.name, p.loader)
	}
	if cfg.jit {
		raw.SetJITEnabled(true)
	}
}

// New creates a new Lua 5.5.1 State cloned rapidly from a compacted stdlib template.
func New(opts ...Option) *State {
	var cfg stateConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	var raw *vm.State
	if cfg.hasLibs {
		raw = vm.NewStateWithLibs(cfg.libs, cfg.noEnv)
	} else if cfg.noEnv {
		raw = vm.NewStateNoEnv()
	} else {
		raw = vm.NewState()
	}
	st := &State{vm: raw}
	raw.SetHost(st)
	applyStateConfig(st, &cfg)
	return st
}

// Template is an immutable, compacted Arena snapshot of a preconfigured Lua 5.5.1 environment.
type Template struct {
	raw *vm.Template
}

// NewTemplate builds a reusable Template snapshot by opening the selected standard libraries,
// applying options, and invoking setup (if non-nil) once.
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
		st := &State{vm: raw}
		raw.SetHost(st)
		if cfg.noEnv {
			raw.SetNoEnv()
		} else if setup != nil {
			raw.ApplyPackageEnv()
		}
		if cfg.hasSeed {
			raw.SetSeed(cfg.seed)
		}
		if cfg.out != nil {
			raw.SetOutput(cfg.out)
		}
		if cfg.errOut != nil {
			raw.SetErrOutput(cfg.errOut)
		}
		if cfg.hasWarn {
			raw.SetWarnHook(cfg.warnFunc)
		}
		if cfg.memLimit > 0 {
			raw.SetMemoryLimit(cfg.memLimit)
		}
		if cfg.allocHook != nil {
			raw.SetAllocHook(cfg.allocHook)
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
	raw := t.raw.Clone(cfg.noEnv)
	st := &State{vm: raw}
	raw.SetHost(st)
	if cfg.hasLibs {
		raw.OpenLibs(cfg.libs)
	}
	applyStateConfig(st, &cfg)
	return st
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

// Close closes pending main-thread <close> variables, runs all remaining __gc finalizers in
// strict LIFO order, flushes/closes open non-standard Lua file handles, and releases Arena memory.
// Implements io.Closer. Calling Close multiple times or on a nil State is safe and idempotent.
func (s *State) Close() error {
	if !s.ready() {
		return nil
	}
	err := s.vm.CloseWithError()
	s.vm.SetHost(nil)
	s.closed = true
	return err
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

// SetMemoryLimit sets or updates the per-State memory cap in bytes (<= 0 disables).
func (s *State) SetMemoryLimit(bytes int64) {
	if s.ready() {
		s.vm.SetMemoryLimit(bytes)
	}
}

// MemoryLimit returns the configured per-State memory cap in bytes (0 = unlimited).
func (s *State) MemoryLimit() int64 {
	if !s.ready() {
		return 0
	}
	return s.vm.MemoryLimit()
}

// SetAllocHook installs or clears an allocation interceptor on s (matching lua_setallocf).
func (s *State) SetAllocHook(fn AllocHook) {
	if s.ready() {
		s.vm.SetAllocHook(fn)
	}
}

// AllocHook returns the currently installed allocation interceptor on s, or nil (matching lua_getallocf).
func (s *State) AllocHook() AllocHook {
	if !s.ready() {
		return nil
	}
	return s.vm.AllocHook()
}

// MemoryUsage returns the current VM-accounted memory usage in bytes.
func (s *State) MemoryUsage() int64 {
	if !s.ready() {
		return 0
	}
	return s.vm.MemoryUsage()
}

// AtPanic installs fn as the unprotected-error panic callback on s and returns the previous
// callback (matching PUC-Rio lua_atpanic).
func (s *State) AtPanic(fn PanicFunc) PanicFunc {
	if s == nil {
		return nil
	}
	prev := s.atPanic
	s.atPanic = fn
	return prev
}

// SetExtra attaches arbitrary host-owned context to s (analogous to LUA_EXTRASPACE).
func (s *State) SetExtra(v any) {
	if s.ready() {
		s.vm.SetExtra(v)
	}
}

// Extra retrieves the host-owned context attached via SetExtra if assignable to T
// (Go 1.27 generic method).
func (s *State) Extra[T any]() (T, bool) {
	var zero T
	if !s.ready() {
		return zero, false
	}
	return s.vm.Extra[T]()
}

// CheckStack ensures the active Lua thread's stack has space for at least extra additional slots
// (matching PUC-Rio lua_checkstack).
func (s *State) CheckStack(extra int) bool {
	if !s.ready() {
		return false
	}
	return s.vm.CheckStack(nil, extra)
}

// Owns reports whether v belongs to this State (or is an immutable/primitive value valid in s).
func (s *State) Owns(v Value) bool {
	if !s.ready() {
		return false
	}
	return s.vm.OwnsValue(v)
}

// MoveValues validates that s and dst share the same VM and that every value in vals belongs to s,
// returning a transferred slice of Values (matching PUC-Rio lua_xmove safety semantics).
func (s *State) MoveValues(dst *State, vals ...Value) ([]Value, error) {
	if !s.ready() || !dst.ready() {
		return nil, ErrStateClosed
	}
	if s.vm != dst.vm {
		return nil, fmt.Errorf("moelua: cannot move values across different Lua VMs")
	}
	out := make([]Value, len(vals))
	for i, v := range vals {
		if !s.Owns(v) {
			return nil, fmt.Errorf("moelua: value at index %d does not belong to source State", i)
		}
		out[i] = v
	}
	return out, nil
}

// SetContext attaches or clears the cancellation context for subsequent execution.
func (s *State) SetContext(ctx context.Context) {
	if s.ready() {
		s.vm.SetContext(ctx)
	}
}

// SetInstructionLimit sets or clears the VM instruction budget (<= 0 disables) and resets
// the executed instruction counter to 0.
func (s *State) SetInstructionLimit(limit int64) {
	if s.ready() {
		s.vm.SetInstructionLimit(limit)
	}
}

// ResetInstructionCount resets the executed instruction counter to 0.
func (s *State) ResetInstructionCount() {
	if s.ready() {
		s.vm.ResetInstructionCount()
	}
}

// InstructionsExecuted returns the number of VM instructions executed while an instruction limit is active.
func (s *State) InstructionsExecuted() int64 {
	if !s.ready() {
		return 0
	}
	return s.vm.InstructionsExecuted()
}

// AddFS registers an io/fs.FS module searcher into package.searchers.
func (s *State) AddFS(fsys fs.FS) {
	if s.ready() {
		s.vm.AddFS(fsys)
	}
}

// AddSearcher appends a custom Go searcher function to package.searchers.
func (s *State) AddSearcher(name string, fn GoFunc) {
	if !s.ready() || fn == nil {
		return
	}
	v, err := s.TryNewFunc(name, fn)
	if err != nil {
		return
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(v)
	s.vm.AddSearcher(s.vm.AsNative(v))
	_ = s.vm.ConsumeMemErr()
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
		ls, err = s.vm.TryIntern(name)
		if err != nil {
			return s.wrapError(err, ErrMem)
		}
		s.vm.PinTemp(vm.StringValue(ls))
		v, err = s.TryNewFunc(name, loader)
		if err != nil {
			return err
		}
		s.vm.PinTemp(v)
	} else {
		var ok bool
		ls, ok = s.vm.LookupString(name)
		if !ok {
			return nil
		}
		s.vm.PinTemp(vm.StringValue(ls))
	}
	if pt := s.vm.PreloadTable(); pt != nil {
		pt.RawSetStr(s.vm, ls, v)
	}
	if err := s.vm.ConsumeMemErr(); err != nil {
		return s.wrapError(err, ErrMem)
	}
	return nil
}

// OpenLibs opens the selected Lua 5.5.1 standard libraries on s (idempotent per library).
func (s *State) OpenLibs(mask LibMask) error {
	if !s.ready() {
		return ErrStateClosed
	}
	s.vm.OpenLibs(mask)
	if err := s.vm.ConsumeMemErr(); err != nil {
		return s.wrapError(err, ErrMem)
	}
	return nil
}

// PreloadLibs registers lazy loaders for the selected Lua 5.5.1 standard libraries into
// package.preload without populating globals.
func (s *State) PreloadLibs(mask LibMask) error {
	if !s.ready() {
		return ErrStateClosed
	}
	s.vm.PreloadLibs(mask)
	if err := s.vm.ConsumeMemErr(); err != nil {
		return s.wrapError(err, ErrMem)
	}
	return nil
}

// OpenSelectedLibs opens the standard libraries selected by load immediately and registers
// lazy package.preload loaders for any remaining libraries selected by preload
// (matching PUC-Rio Lua 5.5 luaL_openselectedlibs).
func (s *State) OpenSelectedLibs(load, preload LibMask) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if load != 0 {
		if err := s.OpenLibs(load); err != nil {
			return err
		}
	}
	rem := preload &^ load
	if rem != 0 {
		if err := s.PreloadLibs(rem); err != nil {
			return err
		}
	}
	return nil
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
	nf := &vm.NativeFunc{
		Name:        name,
		HostFn:      loader,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			res, err := loader(wrapVMState(raw), args)
			return res, toVMError(err)
		},
	}
	v, err := s.vm.RequireLib(name, nf, global)
	if err != nil {
		return Nil(), s.wrapError(err, ErrRun)
	}
	return v, nil
}

// Chunk is an immutable, verified Lua 5.5.1 compiled bytecode prototype.
type Chunk struct {
	proto *bytecode.Proto
}

// Compile compiles Lua 5.5.1 source text into a verified immutable *Chunk.
func Compile(name, src string) (*Chunk, error) {
	p, err := compiler.Compile(name, src)
	if err != nil {
		return nil, &LuaError{Kind: ErrSyntax, Value: None(), Message: err.Error(), Cause: err}
	}
	return &Chunk{proto: p}, nil
}

// CompileReader streams Lua 5.5.1 source text from r into a verified immutable *Chunk.
func CompileReader(name string, r io.Reader) (*Chunk, error) {
	p, err := compiler.CompileReader(name, r)
	if err != nil {
		return nil, &LuaError{Kind: ErrSyntax, Value: None(), Message: err.Error(), Cause: err}
	}
	return &Chunk{proto: p}, nil
}

// LoadChunk decodes and verifies a PUC-Rio Lua 5.5.1 binary chunk using the slice fast path.
func LoadChunk(binary []byte) (*Chunk, error) {
	p, err := bytecode.Undump(binary)
	if err != nil {
		return nil, &LuaError{Kind: ErrSyntax, Value: None(), Message: err.Error(), Cause: err}
	}
	return &Chunk{proto: p}, nil
}

// LoadChunkReader streams and verifies a PUC-Rio Lua 5.5.1 binary chunk from r.
func LoadChunkReader(r io.Reader) (*Chunk, error) {
	p, err := bytecode.UndumpReader(r)
	if err != nil {
		return nil, &LuaError{Kind: ErrSyntax, Value: None(), Message: err.Error(), Cause: err}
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

// Value is a tagged Lua 5.5 value.
type Value = vm.Value

// Nil returns the Lua nil value.
func Nil() Value { return vm.NilValue() }

// Bool returns a Lua boolean value.
func Bool(b bool) Value { return vm.BoolValue(b) }

// Int returns a Lua 64-bit integer value.
func Int(i int64) Value { return vm.IntValue(i) }

// Float returns a Lua 64-bit floating-point value.
func Float(f float64) Value { return vm.FloatValue(f) }

// TryString interns or wraps a Go string as a Lua string Value owned by s after checking
// and accounting for newly allocated string storage against the State's memory controls.
func (s *State) TryString(str string) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	ls, err := s.vm.TryIntern(str)
	if err != nil {
		return vm.NilValue(), s.wrapError(err, ErrMem)
	}
	return vm.StringValue(ls), nil
}

// String interns or wraps a Go string as a Lua string Value owned by s.
func (s *State) String(str string) Value {
	v, err := s.TryString(str)
	if err != nil {
		return vm.NilValue()
	}
	return v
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
func (s *State) SetMetatable(v Value, mt *Table) error {
	if !s.ready() {
		return ErrStateClosed
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(v)
	var rawMT *vm.Table
	if mt != nil {
		if !mt.ready() {
			return ErrStateClosed
		}
		if mt.state != s {
			return fmt.Errorf("moelua: metatable belongs to another State")
		}
		rawMT = mt.raw
		s.vm.PinTemp(vm.TableValue(rawMT))
	}
	s.vm.SetMetatableOf(v, rawMT)
	if err := s.vm.ConsumeMemErr(); err != nil {
		return s.wrapError(err, ErrMem)
	}
	return nil
}

// TryNewMetatable creates and registers a named metatable in the Lua registry (luaL_newmetatable).
func (s *State) TryNewMetatable(name string) (*Table, bool, error) {
	if !s.ready() {
		return nil, false, ErrStateClosed
	}
	key, err := s.vm.TryIntern(name)
	if err != nil {
		return nil, false, s.wrapError(err, ErrMem)
	}
	reg := s.vm.Registry()
	if existing := reg.RawGetStr(s.vm, key); existing.IsTable() {
		return &Table{state: s, raw: s.vm.AsTable(existing)}, false, nil
	}
	mark := s.vm.PinTempMark()
	defer s.vm.UnpinTemp(mark)
	s.vm.PinTemp(vm.StringValue(key))
	mt, err := s.vm.TryNewTable(0, 4)
	if err != nil {
		return nil, false, s.wrapError(err, ErrMem)
	}
	s.vm.PinTemp(vm.TableValue(mt))
	nameKey, err := s.vm.TryIntern("__name")
	if err != nil {
		return nil, false, s.wrapError(err, ErrMem)
	}
	s.vm.PinTemp(vm.StringValue(nameKey))
	mt.RawSetStr(s.vm, nameKey, vm.StringValue(key))
	if err := s.vm.ConsumeMemErr(); err != nil {
		return nil, false, s.wrapError(err, ErrMem)
	}
	reg.RawSetStr(s.vm, key, vm.TableValue(mt))
	if err := s.vm.ConsumeMemErr(); err != nil {
		return nil, false, s.wrapError(err, ErrMem)
	}
	return &Table{state: s, raw: mt}, true, nil
}

// NewMetatable creates and registers a named metatable in the Lua registry (luaL_newmetatable).
func (s *State) NewMetatable(name string) (*Table, bool) {
	mt, created, err := s.TryNewMetatable(name)
	if err != nil {
		return nil, false
	}
	return mt, created
}

// GetMetatableByName retrieves a named metatable previously created with NewMetatable.
func (s *State) GetMetatableByName(name string) *Table {
	if !s.ready() {
		return nil
	}
	ls, ok := s.vm.LookupString(name)
	if !ok {
		return nil
	}
	if existing := s.vm.Registry().RawGetStr(s.vm, ls); existing.IsTable() {
		return &Table{state: s, raw: s.vm.AsTable(existing)}
	}
	return nil
}

// GetMetafield retrieves the raw field named event from v's metatable, or Nil() if absent (luaL_getmetafield).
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

// CallMeta looks up event in v's metatable and, if non-nil, calls it with v (luaL_callmeta).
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

// Traceback returns a Lua 5.5 formatted stack traceback for th (or the active thread when th is nil).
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
	return s.vm.Traceback(rawTh, msg, level)
}

// Handle is a GC-anchored host reference to a Lua Value (analogous to luaL_ref).
type Handle struct {
	state *State
	id    int
	val   Value
}

// Pin anchors v as a live GC root in s until Release is called.
func (s *State) Pin(v Value) *Handle {
	if !s.ready() {
		return nil
	}
	return &Handle{
		state: s,
		id:    s.vm.Ref(v),
		val:   v,
	}
}

// Value returns the anchored Lua Value (or Nil if already released or state closed).
func (h *Handle) Value() Value {
	if h == nil || h.id == 0 || !h.state.ready() {
		return vm.NilValue()
	}
	return h.val
}

// Release unpins the reference so the Lua value may be collected when otherwise unreachable.
func (h *Handle) Release() {
	if h == nil || h.id == 0 {
		return
	}
	if h.state.ready() {
		h.state.vm.Unref(h.id)
	}
	h.id = 0
	h.val = vm.NilValue()
}

// GoFunc is a Go function callable from Lua.
type GoFunc func(s *State, args []Value) ([]Value, error)

// GoFunc1 is a zero-allocation single-return Go function callable from Lua.
type GoFunc1 func(s *State, args []Value) (Value, error)

// TryNewFunc wraps a GoFunc as a Lua callable Value under active memory controls.
func (s *State) TryNewFunc(name string, fn GoFunc) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if fn == nil {
		return vm.NilValue(), nil
	}
	v, err := s.vm.TryAllocNative(&vm.NativeFunc{
		Name:        name,
		HostFn:      fn,
		Collectable: true,
		Fn: func(raw *vm.State, args []vm.Value) ([]vm.Value, error) {
			res, rerr := fn(wrapVMState(raw), args)
			return res, toVMError(rerr)
		},
	})
	if err != nil {
		return Nil(), s.wrapError(err, ErrMem)
	}
	return v, nil
}

// NewFunc wraps a GoFunc as a Lua callable Value (returns Nil on failure).
func (s *State) NewFunc(name string, fn GoFunc) Value {
	v, err := s.TryNewFunc(name, fn)
	if err != nil {
		return vm.NilValue()
	}
	return v
}

// TryNewFunc1 wraps a single-return GoFunc1 as a Lua callable Value under active memory controls.
func (s *State) TryNewFunc1(name string, fn GoFunc1) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	if fn == nil {
		return vm.NilValue(), nil
	}
	v, err := s.vm.TryAllocNative(&vm.NativeFunc{
		Name:        name,
		HostFn:      fn,
		Collectable: true,
		FastFn: func(raw *vm.State, args []vm.Value) (vm.Value, error) {
			res, rerr := fn(wrapVMState(raw), args)
			return res, toVMError(rerr)
		},
	})
	if err != nil {
		return Nil(), s.wrapError(err, ErrMem)
	}
	return v, nil
}

// NewFunc1 wraps a single-return GoFunc1 as a Lua callable Value (returns Nil on failure).
func (s *State) NewFunc1(name string, fn GoFunc1) Value {
	v, err := s.TryNewFunc1(name, fn)
	if err != nil {
		return vm.NilValue()
	}
	return v
}

// RegisterFunc installs a GoFunc as a global variable in _ENV (honoring __newindex).
func (s *State) RegisterFunc(name string, fn GoFunc) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if fn == nil {
		return s.SetGlobal(name, Nil())
	}
	v, err := s.TryNewFunc(name, fn)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// RegisterFunc1 installs a single-return GoFunc1 as a global variable in _ENV (honoring __newindex).
func (s *State) RegisterFunc1(name string, fn GoFunc1) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if fn == nil {
		return s.SetGlobal(name, Nil())
	}
	v, err := s.TryNewFunc1(name, fn)
	if err != nil {
		return err
	}
	return s.SetGlobal(name, v)
}

// Compile compiles Lua 5.5.1 source text into a *Chunk while honoring this State's
// memory controls, cancellation context, and instruction budget.
func (s *State) Compile(name, src string) (*Chunk, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	p, err := s.vm.CompileString(name, src)
	if err != nil {
		return nil, s.wrapError(err, ErrSyntax)
	}
	return &Chunk{proto: p}, nil
}

// CompileReader streams Lua 5.5.1 source text from r into a *Chunk.
func (s *State) CompileReader(name string, r io.Reader) (*Chunk, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	p, err := s.vm.CompileReader(name, r)
	if err != nil {
		return nil, s.wrapError(err, ErrSyntax)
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
		return vm.NilValue(), s.wrapError(err, ErrMem)
	}
	return vm.ClosureValue(cl), nil
}

// LoadReader streams a Lua 5.5.1 text or binary chunk from r (stripping UTF-8 BOM and
// leading '#' line) with optional mode (defaults to LoadModeAny "bt").
func (s *State) LoadReader(chunkName string, r io.Reader, mode ...LoadMode) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	fn, err := s.vm.LoadReaderWithMode(r, chunkName, resolveLoadMode(mode), true)
	if err != nil {
		return Nil(), s.wrapError(err, ErrSyntax)
	}
	return fn, nil
}

// LoadBytes compiles or undumps raw Lua text/binary bytes with optional mode
// (defaults to LoadModeAny "bt"), matching luaL_loadbufferx.
func (s *State) LoadBytes(chunkName string, data []byte, mode ...LoadMode) (Value, error) {
	if !s.ready() {
		return Nil(), ErrStateClosed
	}
	fn, err := s.vm.LoadChunkWithMode(data, chunkName, resolveLoadMode(mode))
	if err != nil {
		return Nil(), s.wrapError(err, ErrSyntax)
	}
	return fn, nil
}

// LoadFile opens and loads a Lua 5.5.1 text or binary file with optional mode
// (defaults to LoadModeAny "bt"), stripping UTF-8 BOM and initial '#' comment (luaL_loadfilex).
func (s *State) LoadFile(path string, mode ...LoadMode) (Value, error) {
	if !s.ready() {
		return Nil(), ErrStateClosed
	}
	f, err := os.Open(path)
	if err != nil {
		msg := fmt.Sprintf("cannot open %s: %v", path, err)
		val := None()
		if ls, ierr := s.vm.TryIntern(msg); ierr == nil {
			val = vm.StringValue(ls)
		}
		return Nil(), &LuaError{
			Kind:    ErrFile,
			Value:   val,
			Message: msg,
			Cause:   err,
		}
	}
	defer f.Close()
	fn, err := s.vm.LoadReaderWithMode(f, "@"+path, resolveLoadMode(mode), true)
	if err != nil {
		return Nil(), s.wrapError(err, ErrSyntax)
	}
	return fn, nil
}

// LoadString compiles or undumps a Lua 5.5.1 chunk string using src as the chunk name (luaL_loadstring).
func (s *State) LoadString(src string) (Value, error) {
	return s.LoadStringNamed(src, src)
}

// LoadStringNamed compiles or undumps a Lua 5.5.1 chunk string with chunkName and optional mode
// (defaults to LoadModeAny "bt").
func (s *State) LoadStringNamed(chunkName, src string, mode ...LoadMode) (Value, error) {
	if !s.ready() {
		return Nil(), ErrStateClosed
	}
	fn, err := s.vm.LoadStringWithMode(src, chunkName, resolveLoadMode(mode))
	if err != nil {
		return Nil(), s.wrapError(err, ErrSyntax)
	}
	return fn, nil
}

// Dump serializes Lua function fn into Lua 5.5.1 binary bytecode (matching lua_dump).
func (s *State) Dump(fn Value, strip bool) ([]byte, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	b, err := s.vm.DumpFunction(fn, strip)
	if err != nil {
		return nil, s.wrapError(err, ErrRun)
	}
	return b, nil
}

// DumpTo streams Lua function fn as Lua 5.5.1 binary bytecode directly into w (matching lua_dump).
func (s *State) DumpTo(fn Value, w io.Writer, strip bool) error {
	if !s.ready() {
		return ErrStateClosed
	}
	if err := s.vm.DumpFunctionTo(fn, w, strip); err != nil {
		return s.wrapError(err, ErrRun)
	}
	return nil
}

// ToString returns a safe Go string copy of a Lua string Value, or ("", false) if v is not a string.
func (s *State) ToString(v Value) (string, bool) {
	if !s.ready() || !v.IsString() {
		return "", false
	}
	return strings.Clone(s.vm.AsString(v).Str()), true
}

// Call invokes a Lua function, GoFunc, or callable table/userdata with args.
func (s *State) Call(fn Value, args ...Value) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	res, err := s.vm.Call(fn, args...)
	if err != nil {
		werr := s.wrapError(err, ErrRun)
		s.notifyPanicIfUnprotected(werr)
		return nil, werr
	}
	return res, nil
}

// Call1 invokes fn(args...) and returns its first result (or Nil if none).
func (s *State) Call1(fn Value, args ...Value) (Value, error) {
	if !s.ready() {
		return vm.NilValue(), ErrStateClosed
	}
	res, err := s.vm.Call1(fn, args...)
	if err != nil {
		werr := s.wrapError(err, ErrRun)
		s.notifyPanicIfUnprotected(werr)
		return Nil(), werr
	}
	return res, nil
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
	ch, err := s.Compile(name, src)
	if err != nil {
		return nil, err
	}
	fn, err := s.Load(ch)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoReader streams and executes a Lua 5.5.1 text or binary chunk from r.
func (s *State) DoReader(chunkName string, r io.Reader) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	fn, err := s.LoadReader(chunkName, r)
	if err != nil {
		return nil, err
	}
	return s.Call(fn)
}

// DoFile streams and executes a Lua 5.5.1 source or binary file.
func (s *State) DoFile(path string) ([]Value, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	fn, err := s.LoadFile(path)
	if err != nil {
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
		return nil, s.wrapError(err, ErrSyntax)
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

// NewTable allocates a new Lua table with optional sequence/record capacity hints.
func (s *State) NewTable(nseq, nrec int) *Table {
	t, err := s.TryNewTable(nseq, nrec)
	if err != nil {
		return nil
	}
	return t
}

// TryNewTable allocates a new Lua table under active memory controls.
func (s *State) TryNewTable(nseq, nrec int) (*Table, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	raw, err := s.vm.TryNewTable(nseq, nrec)
	if err != nil {
		return nil, s.wrapError(err, ErrMem)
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

// Set performs rawset(t, key, val) with GC write barrier under memory controls.
func (t *Table) Set(key, val Value) error {
	if !t.ready() {
		return ErrStateClosed
	}
	mark := t.state.vm.PinTempMark()
	defer t.state.vm.UnpinTemp(mark)
	t.state.vm.PinTemp(vm.TableValue(t.raw))
	t.state.vm.PinTemp(key)
	t.state.vm.PinTemp(val)
	if err := t.raw.RawSet(t.state.vm, key, val); err != nil {
		_ = t.state.vm.ConsumeMemErr()
		return t.state.wrapError(err, ErrRun)
	}
	if err := t.state.vm.ConsumeMemErr(); err != nil {
		return t.state.wrapError(err, ErrMem)
	}
	return nil
}

// GetInt returns rawget(t, i).
func (t *Table) GetInt(i int64) Value {
	if !t.ready() {
		return vm.NilValue()
	}
	return t.raw.RawGetInt(t.state.vm, i)
}

// SetInt performs rawset(t, i, val) with GC write barrier under memory controls.
func (t *Table) SetInt(i int64, val Value) error {
	if !t.ready() {
		return ErrStateClosed
	}
	mark := t.state.vm.PinTempMark()
	defer t.state.vm.UnpinTemp(mark)
	t.state.vm.PinTemp(vm.TableValue(t.raw))
	t.state.vm.PinTemp(val)
	t.raw.RawSetInt(t.state.vm, i, val)
	if err := t.state.vm.ConsumeMemErr(); err != nil {
		return t.state.wrapError(err, ErrMem)
	}
	return nil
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

// SetString performs rawset(t, key, val) with GC write barrier under memory controls.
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
		t.state.vm.PinTemp(vm.TableValue(t.raw))
		t.state.vm.PinTemp(vm.StringValue(ls))
	} else {
		t.state.vm.PinTemp(val)
		t.state.vm.PinTemp(vm.TableValue(t.raw))
		var err error
		ls, err = t.state.vm.TryIntern(key)
		if err != nil {
			return t.state.wrapError(err, ErrMem)
		}
		t.state.vm.PinTemp(vm.StringValue(ls))
	}
	t.raw.RawSetStr(t.state.vm, ls, val)
	if err := t.state.vm.ConsumeMemErr(); err != nil {
		return t.state.wrapError(err, ErrMem)
	}
	return nil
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
func (t *Table) Next(key Value) (nextKey, nextVal Value, ok bool, err error) {
	if !t.ready() {
		return vm.NilValue(), vm.NilValue(), false, ErrStateClosed
	}
	nk, nv, err := t.raw.Next(t.state.vm, key)
	if err != nil {
		return vm.NilValue(), vm.NilValue(), false, t.state.wrapError(err, ErrRun)
	}
	if nk.IsNil() {
		return vm.NilValue(), vm.NilValue(), false, nil
	}
	return nk, nv, true, nil
}

// SetHostHook installs or clears a Go-level debug hook on the currently executing thread
// (analogous to PUC-Rio lua_sethook).
func (s *State) SetHostHook(fn HostHookFunc, mask HookMask, count int) {
	if !s.ready() {
		return
	}
	var rawFn vm.HostHookFunc
	if fn != nil {
		rawFn = func(raw *vm.State, _ *vm.Thread, event vm.HookEvent, line int) error {
			return toVMError(fn(wrapVMState(raw), event, line))
		}
	}
	_ = s.vm.SetHostHookWithOrig(nil, rawFn, fn, mask, count)
}

// SetHostHook installs or clears a Go-level debug hook on th (analogous to PUC-Rio lua_sethook).
func (th *Thread) SetHostHook(fn HostHookFunc, mask HookMask, count int) {
	if !th.ready() {
		return
	}
	var rawFn vm.HostHookFunc
	if fn != nil {
		rawFn = func(raw *vm.State, _ *vm.Thread, event vm.HookEvent, line int) error {
			return toVMError(fn(wrapVMState(raw), event, line))
		}
	}
	_ = th.state.vm.SetHostHookWithOrig(th.raw, rawFn, fn, mask, count)
}

// FormatValue formats any Lua Value owned by s as a Go string (matching tostring without metamethods).
func (s *State) FormatValue(v Value) string {
	if !s.ready() {
		return vm.FormatValue(v)
	}
	return strings.Clone(s.vm.FormatValue(v))
}

// RawEqual implements Lua 5.5 rawequal(a, b) for Values owned by s.
func (s *State) RawEqual(a, b Value) bool {
	if !s.ready() {
		return false
	}
	return s.vm.RawEqual(a, b)
}

// FormatValue formats any Lua Value as a Go string (matching tostring without metamethods).
func FormatValue(v Value) string { return vm.FormatValue(v) }
