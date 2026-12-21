package compiler

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/yuchanns/moelua/bytecode"
)

// DefaultMaxRecursion matches PUC-Rio Lua 5.5.1 LUAI_MAXCCALLS (200).
const DefaultMaxRecursion = 200

// ErrCStackOverflow is returned when compilation exceeds the recursion depth budget
// (matching PUC-Rio Lua 5.5.1 LUA_ERRRUN "C stack overflow", distinct from *SyntaxError).
var ErrCStackOverflow = errors.New("C stack overflow")

const (
	luaIDSize      = 60
	maxShortStrLen = 40
	luaEnv         = "_ENV"
)

// RecursionCounter binds compilation to a caller-owned live recursion budget
// (matching PUC-Rio Lua 5.5.1 L->nCcalls / LUAI_MAXCCALLS) so nested loads,
// reader callbacks, and VM calls share one recursion counter and overflow policy.
type RecursionCounter interface {
	// RecursionDepth returns a pointer to the live shared counter. Compile and
	// CompileReader restore *RecursionDepth() to its entry value on any exit.
	RecursionDepth() *int
	// RecursionLimit returns the overflow threshold (<= 0 uses DefaultMaxRecursion).
	RecursionLimit() int
	// CheckRecursionOverflow is called after incrementing when *RecursionDepth() >= limit.
	// Returning a non-nil error aborts compilation immediately with that error;
	// returning nil permits execution to continue using overflow-handling headroom.
	CheckRecursionOverflow() error
}

// Config configures compilation directly without per-call Option closure allocations.
type Config struct {
	CompatGlobal     bool
	MaxRecursion     int
	SkipFileHeader   bool
	HasSkipHeaderOpt bool
	CloneSource      bool
	CheckMem         func(int64) error
	CheckGC          func() error
	Recursion        RecursionCounter
}

// Option configures compilation behavior.
type Option func(*Config)

// CompatGlobal controls whether "global" is context-sensitive (true, matching
// LUA_COMPAT_GLOBAL=1 default in Lua 5.5.1) or a strict reserved keyword (false).
func CompatGlobal(enable bool) Option {
	return func(c *Config) {
		c.CompatGlobal = enable
	}
}

// SkipFileHeader controls whether leading UTF-8 BOM and initial '#' comment
// lines are skipped. When not set, valid UTF-8 BOM and "#!" shebangs are
// skipped automatically, and any initial '#' line is skipped when name starts
// with '@' (matching luaL_loadfilex).
func SkipFileHeader(enable bool) Option {
	return func(c *Config) {
		c.SkipFileHeader = enable
		c.HasSkipHeaderOpt = true
	}
}

// MaxRecursionDepth sets the maximum syntactic nesting depth before failing
// with ErrCStackOverflow instead of exhausting the Go stack. Defaults to 200.
func MaxRecursionDepth(depth int) Option {
	return func(c *Config) {
		if depth > 0 {
			c.MaxRecursion = depth
		}
	}
}

// WithMemoryCheck registers an optional callback invoked with estimated bytes
// allocated during compilation (e.g. token buffer, bytecode, and constant pools)
// so callers can enforce memory limits incrementally while streaming input.
func WithMemoryCheck(fn func(int64) error) Option {
	return func(c *Config) {
		c.CheckMem = fn
	}
}

// SyntaxError represents a Lua 5.5.1 lexical, syntactic, or semantic compile error.
type SyntaxError struct {
	Source string
	Line   int
	Msg    string
	Near   string
}

func (e *SyntaxError) Error() string {
	var base string
	if e.Source == "" {
		base = fmt.Sprintf("[string \"\"]:%d: %s", e.Line, e.Msg)
	} else {
		base = fmt.Sprintf("%s:%d: %s", chunkID(e.Source), e.Line, e.Msg)
	}
	if e.Near != "" {
		return fmt.Sprintf("%s near %s", base, e.Near)
	}
	return base
}

type compilePanic struct {
	err error
}

func defaultConfig(opts []Option) Config {
	cfg := Config{
		CompatGlobal: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// Compile compiles Lua 5.5.1 source code into a verified PUC-Rio Lua 5.5.1 Proto
// using the zero-copy string fast path.
func Compile(name string, src string, opts ...Option) (*bytecode.Proto, error) {
	cfg := defaultConfig(opts)
	return cfg.Compile(name, src)
}

// CompileReader streams Lua 5.5.1 source code from r into a verified PUC-Rio Lua 5.5.1
// Proto using a ZIO-style chunk buffer without reading the entire input into memory first.
func CompileReader(name string, r io.Reader, opts ...Option) (*bytecode.Proto, error) {
	cfg := defaultConfig(opts)
	return cfg.CompileReader(name, r)
}

// Compile compiles Lua 5.5.1 source code into a verified Proto under c.
func (c *Config) Compile(name string, src string) (*bytecode.Proto, error) {
	return c.compile(name, src, nil)
}

// CompileReader streams Lua 5.5.1 source code from r into a verified Proto under c.
func (c *Config) CompileReader(name string, r io.Reader) (*bytecode.Proto, error) {
	if r == nil {
		return nil, fmt.Errorf("compile: nil reader")
	}
	return c.compile(name, "", r)
}

func (c *Config) compile(name string, src string, r io.Reader) (proto *bytecode.Proto, err error) {
	var callDepth *int
	var savedDepth int
	if c.Recursion != nil {
		callDepth = c.Recursion.RecursionDepth()
		if callDepth != nil {
			savedDepth = *callDepth
		}
	}
	defer func() {
		if callDepth != nil {
			*callDepth = savedDepth
		}
		if rec := recover(); rec != nil {
			if cp, ok := rec.(compilePanic); ok {
				proto = nil
				err = cp.err
				return
			}
			panic(rec)
		}
	}()

	var ls *lexState
	if r != nil {
		ls = newLexStateReader(name, r, c, callDepth)
	} else {
		ls = newLexState(name, src, c, callDepth)
	}
	p := ls.parseMain()
	var verifyMem func(int64) error
	if ls.checkMem != nil {
		verifyMem = func(extra int64) error {
			return ls.checkMem(ls.memUsed + extra)
		}
	}
	if verr := bytecode.VerifyWithLimit(p, verifyMem); verr != nil {
		return nil, verr
	}
	return p, nil
}

// chunkID formats a chunk source name identically to PUC-Rio lobject.c:luaO_chunkid.
func chunkID(source string) string {
	const (
		rets = "..."
		pre  = `[string "`
		pos  = `"]`
	)
	if len(source) == 0 {
		return pre + pos
	}
	bufflen := luaIDSize
	switch source[0] {
	case '=':
		rest := source[1:]
		if len(rest) < bufflen {
			return rest
		}
		return rest[:bufflen-1]
	case '@':
		rest := source[1:]
		if len(rest) < bufflen {
			return rest
		}
		keep := bufflen - len(rets) - 1
		if keep < 0 {
			keep = 0
		}
		return rets + rest[len(rest)-keep:]
	default:
		nl := strings.IndexByte(source, '\n')
		maxBody := bufflen - len(pre) - len(rets) - len(pos) - 1
		if len(source) < maxBody && nl < 0 {
			return pre + source + pos
		}
		body := source
		if nl >= 0 {
			body = body[:nl]
		}
		if len(body) > maxBody {
			body = body[:maxBody]
		}
		return pre + body + rets + pos
	}
}
