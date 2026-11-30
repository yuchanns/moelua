// Package cext enables loading standard Lua 5.5 C extensions (.so / .dylib / .dll)
// in MoeLua by compiling the Lua 5.5.1 C API bridge from source via CGo.
//
// Builds with CGO_ENABLED=0 or -tags nocext compile cleanly against a stub fallback
// where Supported() returns false and Enable/LoadLib/PreloadLib return ErrUnsupported.
package cext

import (
	"errors"

	"github.com/yuchanns/moelua"
)

// ErrUnsupported is returned when native C extension loading is not available
// (for example, when built with CGO_ENABLED=0 or -tags nocext).
var ErrUnsupported = errors.New("cext: native C extensions require a CGo build without -tags nocext")

// Supported reports whether the current build supports loading native Lua 5.5 C extensions.
func Supported() bool {
	return cextSupported
}

// Enable activates Lua 5.5 C extension support on s:
//   - replaces package.loadlib with a working dynamic library loader
//   - replaces the stub C searcher in package.searchers and appends the Lua 5.5 C-root searcher
//
// Calling Enable multiple times on the same State is idempotent.
// The per-State C bridge is attached lazily on the first actual C module load (and released
// automatically on s.Close()), so Enable may safely be called during moelua.NewTemplate setup
// before cloning isolated States.
func Enable(s *moelua.State) error {
	if s == nil {
		return moelua.ErrStateClosed
	}
	raw := s.Raw()
	if raw == nil {
		return moelua.ErrStateClosed
	}
	return enableVM(raw)
}

// LoadLib loads a Lua 5.5 C shared library at path and resolves symbol sym
// (or opens the library globally returning true when sym == "*"), mirroring package.loadlib.
// Attaches the C extension bridge to s automatically if needed without modifying
// package.loadlib or package.searchers.
func LoadLib(s *moelua.State, path, sym string) (moelua.Value, error) {
	if s == nil {
		return moelua.Nil(), moelua.ErrStateClosed
	}
	raw := s.Raw()
	if raw == nil {
		return moelua.Nil(), moelua.ErrStateClosed
	}
	return loadLibVM(raw, path, sym)
}

// PreloadLib registers a lazy C module loader in package.preload[modname] backed by
// symbol sym (defaulting to "luaopen_" + dots-to-underscores when sym == "") inside
// the shared library at path. May safely be called during moelua.NewTemplate setup;
// each cloned State attaches its own isolated C bridge on first require(modname).
func PreloadLib(s *moelua.State, modname, path, sym string) error {
	if s == nil {
		return moelua.ErrStateClosed
	}
	raw := s.Raw()
	if raw == nil {
		return moelua.ErrStateClosed
	}
	return preloadLibVM(raw, modname, path, sym)
}
