package vm

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

const (
	bufModeNo   uint8 = 0
	bufModeFull uint8 = 1
	bufModeLine uint8 = 2
)

// fileInner holds the OS/buffer handles separately from luaFile so runtime.AddCleanup
// can safely flush buffered writes and close the fd when a dropped handle is GC'd
// without retaining a reference to the outer luaFile.
type fileInner struct {
	mu         sync.Mutex
	f          *os.File
	w          *bufio.Writer
	cmd        *exec.Cmd
	removePath string
	closed     bool
	isStd      bool
}

func (fi *fileInner) flush() error {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	if fi.closed || fi.w == nil {
		return nil
	}
	return fi.w.Flush()
}

func (fi *fileInner) isClosed() bool {
	fi.mu.Lock()
	c := fi.closed
	fi.mu.Unlock()
	return c
}

func (fi *fileInner) flushAndClose() error {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	if fi.closed || fi.isStd || fi.f == nil {
		return nil
	}
	fi.closed = true
	var ferr error
	if fi.w != nil {
		ferr = fi.w.Flush()
		fi.w = nil
	}
	err := fi.f.Close()
	fi.f = nil
	if err == nil {
		err = ferr
	}
	if fi.cmd != nil {
		werr := fi.cmd.Wait()
		fi.cmd = nil
		if err == nil {
			err = werr
		}
	}
	if fi.removePath != "" {
		_ = os.Remove(fi.removePath)
		fi.removePath = ""
	}
	return err
}

func cleanupFileInner(fi *fileInner) {
	_ = fi.flushAndClose()
}

type luaFile struct {
	f            *os.File
	r            *bufio.Reader
	w            *bufio.Writer
	inner        *fileInner
	cleanup      runtime.Cleanup
	removePath   string
	cmd          *exec.Cmd
	ownedGoBytes int64
	bufMode      uint8
	closed       bool
	isStd        bool
}

// closedLuaFile is the single immutable sentinel shared by all closed file Userdata
// handles so closed handles retain zero per-file Go heap payloads.
var closedLuaFile = &luaFile{closed: true}

const (
	luaFileStructBytes = int64(unsafe.Sizeof(luaFile{})) + int64(unsafe.Sizeof(fileInner{}))
	execCmdBaseBytes   = int64(unsafe.Sizeof(exec.Cmd{})) + 3*int64(unsafe.Sizeof(""))
	openFilePtrBytes   = int64(unsafe.Sizeof((*fileInner)(nil)))
)

func (lf *luaFile) memBytes() int64 {
	if lf == nil || lf.closed {
		return 0
	}
	var n int64
	if !lf.isStd {
		n = luaFileStructBytes + int64(len(lf.removePath)) + lf.ownedGoBytes
	}
	if lf.w != nil {
		n += int64(lf.w.Size())
	}
	if lf.r != nil {
		n += int64(lf.r.Size())
	}
	return n
}

func (s *State) ensureFileReader(lf *luaFile) (*bufio.Reader, error) {
	if lf.r != nil {
		return lf.r, nil
	}
	const defaultBufSize = 4096
	if s.memLimit > 0 {
		if err := s.checkMem(defaultBufSize); err != nil {
			return nil, err
		}
	}
	lf.r = bufio.NewReaderSize(lf.f, defaultBufSize)
	s.addExtraMem(int64(lf.r.Size()), true)
	return lf.r, nil
}

func (lf *luaFile) flushWriter() error {
	if lf.inner != nil {
		lf.inner.mu.Lock()
		defer lf.inner.mu.Unlock()
		if lf.inner.closed {
			return nil
		}
		if lf.w != nil {
			err := lf.w.Flush()
			if err != nil {
				// Clear sticky bufio.Writer error so subsequent writes/close match C stdio
				// (e.g., files.lua:474-479 writing to /dev/full after a failed flush).
				lf.w.Reset(lf.f)
			}
			return err
		}
		return nil
	}
	if lf.w != nil {
		err := lf.w.Flush()
		if err != nil {
			lf.w.Reset(lf.f)
		}
		return err
	}
	return nil
}

func (lf *luaFile) closeFile() error {
	if lf.closed {
		return fmt.Errorf("attempt to use a closed file")
	}
	if lf.isStd {
		return fmt.Errorf("cannot close standard file")
	}
	lf.closed = true
	lf.cleanup.Stop()
	lf.cleanup = runtime.Cleanup{}
	var err error
	if lf.inner != nil {
		lf.inner.mu.Lock()
		lf.inner.w = lf.w
		lf.inner.mu.Unlock()
		err = lf.inner.flushAndClose()
		lf.inner = nil
	} else {
		ferr := lf.flushWriter()
		err = lf.f.Close()
		if err == nil {
			err = ferr
		}
		if lf.cmd != nil {
			werr := lf.cmd.Wait()
			if err == nil {
				err = werr
			}
		}
	}
	lf.f = nil
	lf.cmd = nil
	lf.w = nil
	lf.r = nil
	lf.removePath = ""
	lf.ownedGoBytes = 0
	return err
}

// writeLuaOutput writes str to w without exposing borrowed Arena or external string
// backing memory to custom Go io.Writer / io.StringWriter implementations that may retain
// strings across Lua GC, external release, or State.Close. Standard library terminal sinks
// that copy synchronously or discard (*os.File, *bytes.Buffer, *strings.Builder, io.Discard)
// avoid extra copies.
func writeLuaOutput(w io.Writer, str string) {
	if w == io.Discard {
		return
	}
	if len(str) == 0 {
		_, _ = io.WriteString(w, "")
		return
	}
	switch dst := w.(type) {
	case *os.File:
		_, _ = dst.WriteString(str)
	case *bytes.Buffer:
		_, _ = dst.WriteString(str)
	case *strings.Builder:
		_, _ = dst.WriteString(str)
	default:
		if sw, ok := w.(io.StringWriter); ok {
			_, _ = sw.WriteString(strings.Clone(str))
		} else {
			_, _ = w.Write([]byte(str))
		}
	}
}

func (s *State) emitWarning(parts ...string) {
	if !s.warnOn || s.errOut == nil {
		return
	}
	_, _ = io.WriteString(s.errOut, "Lua warning: ")
	for _, p := range parts {
		writeLuaOutput(s.errOut, p)
	}
	_, _ = io.WriteString(s.errOut, "\n")
}

func nativeWarn(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		got := "no value"
		if len(args) > 0 {
			got = s.objTypeName(args[0])
		}
		return nil, fmt.Errorf("bad argument #1 to 'warn' (string expected, got %s)", got)
	}
	for i := 1; i < len(args); i++ {
		if !args[i].IsString() && !args[i].IsNumber() {
			return nil, fmt.Errorf("bad argument #%d to 'warn' (string expected, got %s)", i+1, s.objTypeName(args[i]))
		}
	}
	if len(args) == 1 && args[0].IsString() {
		first := s.strVal(args[0])
		if strings.HasPrefix(first, "@") {
			switch first {
			case "@on":
				s.warnOn = true
			case "@off":
				s.warnOn = false
			}
			return nil, nil
		}
	}
	if !s.warnOn || s.errOut == nil {
		return nil, nil
	}
	// Stream arguments directly to s.errOut without allocating a concatenated buffer
	// (matches Lua 5.5 lbaselib.c:luaB_warn).
	_, _ = io.WriteString(s.errOut, "Lua warning: ")
	for _, a := range args {
		if a.IsString() {
			writeLuaOutput(s.errOut, s.strVal(a))
		} else {
			_, _ = io.WriteString(s.errOut, s.FormatValue(a))
		}
	}
	_, _ = io.WriteString(s.errOut, "\n")
	return nil, nil
}

type loadReaderLuaErr struct {
	val Value
}

func (e loadReaderLuaErr) Error() string { return "reader error" }

type syntaxErr struct {
	err error
}

func (e syntaxErr) Error() string { return e.err.Error() }

func (e syntaxErr) Unwrap() error { return e.err }

// WrapSyntaxError classifies a binary chunk or load-mode error as ErrorSyntax (LUA_ERRSYNTAX)
// without overriding an already-classified Lua error (such as ErrorMemory or ErrorFile).
func WrapSyntaxError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := ErrorKindOf(err); ok {
		return err
	}
	var lre loadReaderLuaErr
	if errors.As(err, &lre) || errors.Is(err, errCoroCloseSelf) {
		return err
	}
	return syntaxErr{err: err}
}

type loadFileReadErr struct {
	err error
}

func (e loadFileReadErr) Error() string { return e.err.Error() }

func (e loadFileReadErr) Unwrap() error { return e.err }

// WrapFileError classifies a file open or read error as ErrorFile (LUA_ERRFILE).
func WrapFileError(err error) error {
	if err == nil {
		return nil
	}
	var fre loadFileReadErr
	if errors.As(err, &fre) {
		return err
	}
	return loadFileReadErr{err: err}
}

func bufferedReader(r io.Reader) *bufio.Reader {
	if br, ok := r.(*bufio.Reader); ok {
		return br
	}
	return bufio.NewReader(r)
}

func (s *State) stringArgView(v Value) (string, bool) {
	if v.IsString() {
		return s.strVal(v), true
	}
	if v.IsNumber() {
		return s.FormatValue(v), true
	}
	return "", false
}

func (s *State) stdinFile() (*luaFile, bool) {
	if s.stdinRef == arena.NullRef {
		return nil, false
	}
	return s.asLuaFile(userdataRefValue(s.stdinRef))
}

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// fileErrByteReader wraps a caller-owned *bufio.Reader without adding a second
// buffer, preserving both ReadByte (used by bytecode.UndumpReaderWithLimit) and
// unread trailing bytes while classifying non-EOF read errors as ErrorFile.
type fileErrByteReader struct {
	br *bufio.Reader
}

func (f fileErrByteReader) Read(p []byte) (int, error) {
	n, err := f.br.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, WrapFileError(err)
	}
	return n, err
}

func (f fileErrByteReader) ReadByte() (byte, error) {
	b, err := f.br.ReadByte()
	if err != nil && !errors.Is(err, io.EOF) {
		return b, WrapFileError(err)
	}
	return b, err
}

func (f fileErrByteReader) Buffered() int { return f.br.Buffered() }

func (f fileErrByteReader) Discard(n int) (int, error) { return f.br.Discard(n) }

func (f fileErrByteReader) Peek(n int) ([]byte, error) {
	b, err := f.br.Peek(n)
	if err != nil && !errors.Is(err, io.EOF) {
		if isMemError(err) {
			return b, err
		}
		return b, WrapFileError(err)
	}
	return b, err
}

// UndumpReader streams and verifies a Lua 5.5.1 binary chunk from r, classifying non-EOF
// underlying read errors as ErrorFile and malformed/truncated bytecode as ErrorSyntax while
// preserving caller-owned *bufio.Reader buffering.
func UndumpReader(r io.Reader) (*bytecode.Proto, error) {
	if r == nil {
		return nil, WrapFileError(fmt.Errorf("undump: nil reader"))
	}
	br := bufferedReader(r)
	p, err := bytecode.UndumpReader(fileErrByteReader{br: br})
	if err != nil {
		return nil, WrapSyntaxError(err)
	}
	return p, nil
}

// luaFuncReader adapts a Lua reader function passed to load(reader, ...) into a lazy,
// ZIO-style io.Reader without draining the whole stream into memory before compiling/undumping.
type luaFuncReader struct {
	s    *State
	fn   Value
	cur  string
	off  int
	eof  bool
	temp *tempMemTracker
}

func (r *luaFuncReader) Read(p []byte) (int, error) {
	if r.off < len(r.cur) {
		n := copy(p, r.cur[r.off:])
		r.off += n
		if r.off >= len(r.cur) {
			if r.temp != nil {
				r.temp.sub(r.s, int64(len(r.cur)))
			}
			r.cur = ""
			r.off = 0
		}
		return n, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	// Match lbaselib.c:378 (generic_reader): re-read live slot 1 before every call.
	fn := r.s.nativeArgSlot(0, r.fn)
	r.fn = fn
	res, err := r.s.callUnprotected(fn)
	if err != nil {
		r.eof = true
		var ev Value
		var uerr error
		if le, ok := err.(*LuaError); ok && le.xpHandled {
			ev = r.s.normalizeErrVal(le.Val)
		} else {
			ev, uerr = r.s.applyActiveErrHandler(err)
		}
		if uerr != nil {
			return 0, uerr
		}
		return 0, loadReaderLuaErr{val: ev}
	}
	if len(res) == 0 || res[0].IsNil() {
		r.eof = true
		return 0, io.EOF
	}
	root := res[0]
	if !root.IsString() && !root.IsNumber() {
		r.eof = true
		ev, uerr := r.s.applyActiveErrHandler(fmt.Errorf("reader function must return a string"))
		if uerr != nil {
			return 0, uerr
		}
		return 0, loadReaderLuaErr{val: ev}
	}
	// Match lbaselib.c:386 (generic_reader -> lua_tolstring): convert numeric reader pieces
	// via coerceValStringRooted so Lua string interning, luaC_checkGC, and any debug.setlocal
	// override occur before the next read.
	var piece string
	if root.IsString() {
		piece = r.s.strVal(root)
	} else {
		var cerr error
		piece, root, _, cerr = r.s.coerceValStringRooted(root, NilValue())
		if cerr != nil {
			r.eof = true
			return 0, cerr
		}
	}
	if piece == "" {
		r.eof = true
		return 0, io.EOF
	}
	n := copy(p, piece)
	if n < len(piece) {
		rem := len(piece) - n
		if r.temp != nil {
			if err := r.temp.addWithRoots(r.s, int64(rem), []Value{root}); err != nil {
				r.eof = true
				return 0, err
			}
			// Re-fetch zero-copy view in case emergency GC ran while root was rooted.
			if root.IsString() {
				piece = r.s.strVal(root)
			}
		}
		// Clone only the uncopied remainder so Arena GC cannot invalidate r.cur across Read calls.
		r.cur = strings.Clone(piece[n:])
		r.off = 0
	}
	return n, nil
}

func (s *State) undumpBytes(data []byte) (*bytecode.Proto, error) {
	var (
		p   *bytecode.Proto
		err error
	)
	if s.memLimit > 0 {
		var temp tempMemTracker
		defer temp.release(s)
		p, err = bytecode.UndumpWithLimit(data, func(n int64) error {
			return temp.set(s, n)
		})
	} else {
		p, err = bytecode.Undump(data)
	}
	if err != nil {
		return nil, WrapSyntaxError(err)
	}
	return p, nil
}

type compileScope struct {
	th           *Thread
	savedNCcalls int
	closeLevel   int
	savedNFrame  int
	savedTop     int
}

func (s *State) beginCompileScope() compileScope {
	cs := compileScope{
		savedNCcalls: s.nCcalls,
		th:           s.cur(),
	}
	if cs.th != nil {
		cs.closeLevel = s.luaFrameTop(cs.th)
		cs.savedNFrame = cs.th.nframe
		cs.savedTop = cs.th.top
		cs.th.nny++
	}
	return cs
}

func (s *State) endCompileScope(cs compileScope, err error, materialize bool) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	s.nCcalls = cs.savedNCcalls
	th := cs.th
	if th != nil {
		if err != nil && !errors.Is(err, errCoroCloseSelf) {
			s.unwindFramesTo(th, cs.savedNFrame)
			if th.hasTBCAtOrAbove(cs.closeLevel) {
				// Match ldo.c:1094 inside luaD_protectedparser (ldo.c:1183):
				// close <close> variables and upvalues opened by a failing reader AFTER restoring L->nCcalls.
				var (
					lre    loadReaderLuaErr
					le     *LuaError
					errVal Value
					isLRE  bool
				)
				errStatus := closeStatusFromErr(err)
				if errors.As(err, &lre) {
					errVal = lre.val
					isLRE = true
				} else if errors.As(err, &le) {
					if le.kind == ErrorMemory {
						errVal = StringValue(s.intern.fixedErrorString("not enough memory"))
					} else {
						errVal = le.Val
					}
				} else {
					conv := s.convertRuntimeError(th, err, true)
					errVal = conv.val
					errStatus = conv.status
				}
				if s.closeSelfPending {
					err = errCoroCloseSelf
				} else {
					closeRes := th.closeAllSync(s, cs.closeLevel, errStatus, errVal)
					if s.IsClosed() {
						return ErrStateClosed
					}
					if s.closeSelfPending {
						err = errCoroCloseSelf
					} else if closeRes.raised || closeRes.errVal != errVal || closeRes.status != errStatus {
						if isLRE {
							err = loadReaderLuaErr{val: closeRes.errVal}
						} else {
							var cause error
							var isCallDepth bool
							if closeRes.raised && closeRes.status == closeErrRun {
								cause = closeRes.cause
								isCallDepth = closeRes.isCallDepth
							}
							err = &LuaError{
								Val:         closeRes.errVal,
								cause:       cause,
								xpHandled:   !closeRes.raised,
								kind:        errorKindFromCloseStatus(closeRes.status),
								isCallDepth: isCallDepth,
							}
						}
					}
				}
			} else if th.openUpval != arena.NullRef {
				th.closeUpvals(s, cs.closeLevel)
			}
		}
		if th.top != cs.savedTop && (err == nil || !errors.Is(err, errCoroCloseSelf)) {
			if th.top > cs.savedTop {
				st := th.stackSlice(s.arena)
				if end := min(th.top, len(st)); cs.savedTop < end {
					fillNil(st[cs.savedTop:end])
				}
			}
			th.top = cs.savedTop
		}
		th.nny--
	}
	if err != nil && (materialize || cs.savedNCcalls == 0) {
		return s.materializeLuaError(err)
	}
	return err
}

func (s *State) compileText(name, src string, r io.Reader, hasSkipOpt, skipHeader, cloneSource bool, checkMem func(int64) error, checkGC func() error) (*bytecode.Proto, error) {
	cfg := compiler.Config{
		CompatGlobal:     true,
		SkipFileHeader:   skipHeader,
		HasSkipHeaderOpt: hasSkipOpt,
		CloneSource:      cloneSource,
		CheckMem:         checkMem,
		CheckGC:          checkGC,
		Recursion:        (*stateRecursion)(s),
	}
	if r != nil {
		return cfg.CompileReader(name, r)
	}
	return cfg.Compile(name, src)
}

func (s *State) loadChunkString(src, chunkName, mode string, env Value, hasEnv, stripFileHeader, cloneSource bool) (res Value, err error) {
	// Match lapi.c:1125 (lua_load): check GC before parsing or undumping.
	if err := s.gcCheckWithVal(env); err != nil {
		return NilValue(), err
	}
	isBin := len(src) > 0 && src[0] == 0x1b
	if isBin {
		if strings.IndexByte(mode, 'b') < 0 {
			return NilValue(), WrapSyntaxError(fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode))
		}
	} else {
		if strings.IndexByte(mode, 't') < 0 {
			return NilValue(), WrapSyntaxError(fmt.Errorf("attempt to load a text chunk (mode is '%s')", mode))
		}
		if s.customCompiler && s.compilerFn == nil {
			return NilValue(), fmt.Errorf("text compiler not configured")
		}
	}
	cs := s.beginCompileScope()
	defer func() {
		err = s.endCompileScope(cs, err, false)
	}()
	if isBin {
		p, err := s.undumpBytes(unsafe.Slice(unsafe.StringData(src), len(src)))
		if err != nil {
			return NilValue(), err
		}
		cl, err := s.loadProto(p, true, env, hasEnv)
		if err != nil {
			return NilValue(), err
		}
		return ClosureValue(cl), nil
	}
	var p *bytecode.Proto
	if !s.customCompiler {
		if s.memLimit > 0 {
			var temp tempMemTracker
			defer temp.release(s)
			var roots []Value
			if hasEnv && env.IsGCObject() {
				roots = []Value{env}
			}
			p, err = s.compileText(chunkName, src, nil, true, stripFileHeader, cloneSource, func(n int64) error {
				return temp.setWithRoots(s, n, roots)
			}, nil)
			temp.release(s)
		} else {
			p, err = s.compileText(chunkName, src, nil, true, stripFileHeader, cloneSource, nil, nil)
		}
	} else {
		var temp tempMemTracker
		defer temp.release(s)
		if cloneSource {
			sameView := len(chunkName) == len(src) && unsafe.StringData(chunkName) == unsafe.StringData(src)
			need := int64(len(src))
			if !sameView {
				need += int64(len(chunkName))
			}
			if need > 0 {
				var roots []Value
				if hasEnv && env.IsGCObject() {
					roots = []Value{env}
				}
				if merr := temp.addWithRoots(s, need, roots); merr != nil {
					return NilValue(), merr
				}
			}
			src = strings.Clone(src)
			if sameView {
				chunkName = src
			} else {
				chunkName = strings.Clone(chunkName)
			}
		}
		p, err = s.compilerFn(chunkName, src)
		temp.release(s)
	}
	if err != nil {
		return NilValue(), err
	}
	cl, err := s.loadProto(p, true, env, hasEnv)
	if err != nil {
		return NilValue(), err
	}
	return ClosureValue(cl), nil
}

func (s *State) loadChunkBytes(data []byte, chunkName, mode string, env Value, hasEnv bool) (Value, error) {
	isBin := len(data) > 0 && data[0] == 0x1b
	if isBin {
		// Match lapi.c:1125 (lua_load): check GC before undumping.
		if err := s.gcCheckWithVal(env); err != nil {
			return NilValue(), err
		}
		allowBin := strings.IndexByte(mode, 'b') >= 0
		if !allowBin {
			return NilValue(), WrapSyntaxError(fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode))
		}
		p, err := s.undumpBytes(data)
		if err != nil {
			return NilValue(), err
		}
		cl, err := s.loadProto(p, true, env, hasEnv)
		if err != nil {
			return NilValue(), err
		}
		return ClosureValue(cl), nil
	}
	if !s.customCompiler {
		// Default compiler only reads ls.src byte-by-byte and never retains slices of it.
		src := unsafe.String(unsafe.SliceData(data), len(data))
		return s.loadChunkString(src, chunkName, mode, env, hasEnv, false, false)
	}
	var temp tempMemTracker
	defer temp.release(s)
	if len(data) > 0 {
		var roots []Value
		if hasEnv && env.IsGCObject() {
			roots = []Value{env}
		}
		if err := temp.addWithRoots(s, int64(len(data)), roots); err != nil {
			return NilValue(), err
		}
	}
	return s.loadChunkString(string(data), chunkName, mode, env, hasEnv, false, false)
}

func (s *State) loadChunkReader(r io.Reader, chunkName, mode string, env Value, hasEnv, stripFileHeader, cloneSource bool) (res Value, err error) {
	// Match lapi.c:1125 (lua_load): run luaC_checkGC BEFORE initializing ZIO or calling reader.
	if s.gcNeedsCheck() {
		var readerFn Value
		if lr, ok := r.(*luaFuncReader); ok {
			readerFn = lr.fn
		}
		if err := s.gcCheckWithRoots(readerFn, env, NilValue()); err != nil {
			return NilValue(), err
		}
		if lr, ok := r.(*luaFuncReader); ok {
			lr.fn = s.nativeArgSlot(0, lr.fn)
		}
	}
	cs := s.beginCompileScope()
	defer func() {
		err = s.endCompileScope(cs, err, false)
	}()
	var (
		brTemp     tempMemTracker
		readerTemp tempMemTracker
		streamTemp tempMemTracker
	)
	defer func() {
		streamTemp.release(s)
		readerTemp.release(s)
		brTemp.release(s)
	}()
	var roots []Value
	if hasEnv && env.IsGCObject() {
		roots = []Value{env}
	}
	if lr, ok := r.(*luaFuncReader); ok {
		lr.temp = &readerTemp
		// Reserve a parser anchor slot on the active frameNative (matching ldo.c:1138
		// without storing a duplicate copy of lr.fn that would keep an old reader alive
		// after debug.setlocal replaces slot 1). Only root lr.fn in roots outside frameNative.
		if cs.th != nil && cs.th.nframe > 0 && cs.th.framesSlice(s.arena)[cs.th.nframe-1].kind == frameNative {
			if cs.th.top >= cs.th.stackLen {
				if err := cs.th.ensureStack(s, cs.th.top+1); err != nil {
					return NilValue(), err
				}
			}
			cs.th.stackSlice(s.arena)[cs.th.top] = NilValue()
			cs.th.top++
		} else if lr.fn.IsGCObject() {
			roots = append(roots, lr.fn)
		}
	}
	if _, alreadyBuf := r.(*bufio.Reader); !alreadyBuf {
		if merr := brTemp.addWithRoots(s, 4096, roots); merr != nil {
			return NilValue(), merr
		}
	}
	br := bufferedReader(r)
	var streamReader io.Reader = br
	if stripFileHeader {
		streamReader = fileErrByteReader{br: br}
		// Strip optional UTF-8 BOM (only peek 3 bytes if byte 0 == 0xEF).
		b0, err := br.Peek(1)
		if err != nil && !errors.Is(err, io.EOF) {
			if isMemError(err) {
				return NilValue(), err
			}
			return NilValue(), loadFileReadErr{err: err}
		}
		if len(b0) == 1 && b0[0] == 0xEF {
			b3, perr := br.Peek(3)
			if perr != nil && !errors.Is(perr, io.EOF) {
				if isMemError(perr) {
					return NilValue(), perr
				}
				return NilValue(), loadFileReadErr{err: perr}
			}
			if len(b3) == 3 && b3[0] == 0xEF && b3[1] == 0xBB && b3[2] == 0xBF {
				_, _ = br.Discard(3)
			}
		}
		// Strip optional initial '#' comment line (lauxlib.c:luaL_loadfilex).
		b0, err = br.Peek(1)
		if err != nil && !errors.Is(err, io.EOF) {
			if isMemError(err) {
				return NilValue(), err
			}
			return NilValue(), loadFileReadErr{err: err}
		}
		if len(b0) == 1 && b0[0] == '#' {
			for {
				pb, perr := br.Peek(1)
				if perr != nil {
					if errors.Is(perr, io.EOF) {
						break
					}
					if isMemError(perr) {
						return NilValue(), perr
					}
					return NilValue(), loadFileReadErr{err: perr}
				}
				if pb[0] == '\n' {
					b2, perr2 := br.Peek(2)
					if perr2 != nil && !errors.Is(perr2, io.EOF) {
						if isMemError(perr2) {
							return NilValue(), perr2
						}
						return NilValue(), loadFileReadErr{err: perr2}
					}
					// Keep '\n' for text chunks so line 2 stays line 2; consume it if binary chunk follows.
					if len(b2) == 2 && b2[1] == 0x1b {
						_, _ = br.Discard(1)
					}
					break
				}
				if _, rerr := br.ReadByte(); rerr != nil {
					if errors.Is(rerr, io.EOF) {
						break
					}
					if isMemError(rerr) {
						return NilValue(), rerr
					}
					return NilValue(), loadFileReadErr{err: rerr}
				}
			}
		}
	}

	b0, err := br.Peek(1)
	if err != nil && !errors.Is(err, io.EOF) {
		if isMemError(err) {
			return NilValue(), err
		}
		if stripFileHeader {
			return NilValue(), loadFileReadErr{err: err}
		}
		return NilValue(), err
	}
	isBin := len(b0) == 1 && b0[0] == 0x1b
	checkMem := func(n int64) error {
		return streamTemp.setWithRoots(s, n, roots)
	}
	if isBin {
		allowBin := strings.IndexByte(mode, 'b') >= 0
		if !allowBin {
			return NilValue(), WrapSyntaxError(fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode))
		}
		p, uerr := bytecode.UndumpReaderWithLimit(streamReader, checkMem)
		if uerr != nil {
			return NilValue(), WrapSyntaxError(uerr)
		}
		streamTemp.release(s)
		readerTemp.release(s)
		brTemp.release(s)
		cl, lerr := s.loadProto(p, true, env, hasEnv)
		if lerr != nil {
			return NilValue(), lerr
		}
		return ClosureValue(cl), nil
	}
	allowText := strings.IndexByte(mode, 't') >= 0
	if !allowText {
		return NilValue(), WrapSyntaxError(fmt.Errorf("attempt to load a text chunk (mode is '%s')", mode))
	}
	if s.customCompiler && s.compilerFn == nil {
		return NilValue(), fmt.Errorf("text compiler not configured")
	}
	var p *bytecode.Proto
	if !s.customCompiler {
		var checkGC func() error
		if len(roots) == 0 {
			checkGC = s.gcCheckAtCur
		} else {
			r0 := roots[0]
			r1 := NilValue()
			if len(roots) > 1 {
				r1 = roots[1]
			}
			checkGC = func() error {
				return s.gcCheckWithRoots(r0, r1, NilValue())
			}
		}
		p, err = s.compileText(chunkName, "", streamReader, true, false, cloneSource, checkMem, checkGC)
		if err != nil {
			return NilValue(), err
		}
	} else {
		// Custom host compiler registered via SetCompiler: read bounded stream and keep
		// its backing string accounted in Temporary across the host callback.
		src, rerr := s.readBoundedStream(streamReader, &streamTemp, roots)
		if rerr != nil {
			return NilValue(), rerr
		}
		if cloneSource {
			if len(chunkName) > 0 {
				if merr := streamTemp.addWithRoots(s, int64(len(chunkName)), roots); merr != nil {
					return NilValue(), merr
				}
			}
			chunkName = strings.Clone(chunkName)
		}
		p, err = s.compilerFn(chunkName, src)
		if err != nil {
			return NilValue(), err
		}
	}
	streamTemp.release(s)
	readerTemp.release(s)
	brTemp.release(s)
	cl, lerr := s.loadProto(p, true, env, hasEnv)
	if lerr != nil {
		return NilValue(), lerr
	}
	return ClosureValue(cl), nil
}

func (s *State) readBoundedStream(r io.Reader, temp *tempMemTracker, roots []Value) (string, error) {
	b := tempByteBuf{
		temp:   temp,
		roots:  roots,
		maxLen: maxLuaStringLen,
	}
	if err := b.readFrom(s, r, -1, 4096); err != nil {
		b.release(s)
		return "", err
	}
	if b.ext.Active() {
		out := string(b.buf)
		b.freeResBuf(s)
		b.buf = nil
		b.temp.setNoGC(s, int64(len(out)))
		return out, nil
	}
	return unsafe.String(unsafe.SliceData(b.buf), len(b.buf)), nil
}

func (s *State) internErrStr(msg string) Value {
	if ls, err := s.Intern(msg); err == nil {
		return StringValue(ls)
	}
	return StringValue(s.intern.fixedErrorString("not enough memory"))
}

// setLoadedEnv mirrors lbaselib.c:327-331 (load_aux): assigns the live env argument
// to the loaded closure's first upvalue after chunk loading completes.
func (s *State) setLoadedEnv(fn, env Value) {
	if !fn.IsClosure() {
		return
	}
	cl := s.asClosure(fn)
	if cl.nUpvals > 0 {
		s.closureUpval(cl, 0).Set(s, env)
	}
}

// scanLoadMode mirrors lbaselib.c:342-349 (getMode): truncates mode at its first NUL
// byte (matching C strchr) and reports whether fixed-buffer mode 'B' appeared before NUL.
func scanLoadMode(mode string) (string, bool) {
	if mode == "t" || mode == "bt" || mode == "b" || mode == "tb" {
		return mode, false
	}
	if nul := strings.IndexByte(mode, 0); nul >= 0 {
		mode = mode[:nul]
	}
	return mode, strings.IndexByte(mode, 'B') >= 0
}

// optLoadMode mirrors lbaselib.c:342-349 (getMode): reads optional mode slot idx+1 via
// shared optStringArg, stops at the first NUL byte, and rejects fixed-buffer mode 'B'.
func (s *State) optLoadMode(args []Value, idx int, fnName string, reread bool, pin1 Value) (strArg, error) {
	res, err := s.optStringArg(args, idx, "bt", fnName, reread, pin1, NilValue())
	if err != nil || !res.present {
		return res, err
	}
	mode, hasB := scanLoadMode(res.str)
	if hasB {
		return strArg{gcRan: res.gcRan}, fmt.Errorf("bad argument #%d to '%s' (invalid mode)", idx+1, fnName)
	}
	res.str = mode
	return res, nil
}

func nativeLoad(s *State, args []Value) ([]Value, error) {
	// Match lbaselib.c:390-406 (luaB_load): convert slot 1 if string/number, then read
	// mode (slot 3), then read chunkname (slot 2), and finally check function type if !isStr.
	var (
		srcVal       Value
		strSrc       string
		isStr        bool
		gcMayHaveRun bool
	)
	if len(args) > 0 {
		if args[0].IsString() {
			srcVal = args[0]
			strSrc = s.strVal(srcVal)
			isStr = true
		} else if args[0].IsNumber() {
			srcArg, cerr := s.coerceArgString(0, args[0], NilValue(), NilValue())
			if cerr != nil {
				return nil, cerr
			}
			strSrc = srcArg.str
			srcVal = srcArg.val
			isStr = true
			gcMayHaveRun = srcArg.gcRan
		}
	}
	mode, err := s.optLoadMode(args, 2, "load", gcMayHaveRun, srcVal)
	if err != nil {
		return nil, err
	}
	if mode.gcRan {
		gcMayHaveRun = true
	}
	defaultName := "=(load)"
	if isStr {
		defaultName = strSrc
	}
	name, err := s.optStringArg(args, 1, defaultName, "load", gcMayHaveRun, srcVal, mode.val)
	if err != nil {
		return nil, err
	}
	if name.gcRan {
		gcMayHaveRun = true
	}
	// Chunk name follows C string semantics (lbaselib.c:395-402 / lparser.c:2181);
	// never truncate strSrc itself.
	chunkName := cStringPrefix(name.str)
	hasEnv := len(args) >= 4
	var (
		fn  Value
		pin tempPin
	)
	if isStr {
		if s.gcNeedsCheck() || s.allocCanFail() || s.customCompiler {
			pin = s.pinTempValues(srcVal, mode.val, name.val)
		}
		fn, err = s.loadChunkString(strSrc, chunkName, mode.str, NilValue(), false, false, true)
	} else {
		if len(args) == 0 {
			return nil, s.typeArgErr(1, "load", "function", NilValue(), false)
		}
		fnArg := args[0]
		if gcMayHaveRun {
			fnArg = s.nativeArgSlot(0, fnArg)
		}
		if !fnArg.IsFunction() {
			return nil, s.typeArgErr(1, "load", "function", fnArg, true)
		}
		lr := &luaFuncReader{s: s, fn: fnArg}
		pin = s.pinTempValues(mode.val, name.val, NilValue())
		fn, err = s.loadChunkReader(lr, chunkName, mode.str, NilValue(), false, false, true)
	}
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	pin.unpin(s)
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			return nil, err
		}
		var rle loadReaderLuaErr
		if errors.As(err, &rle) {
			return []Value{NilValue(), rle.val}, nil
		}
		var le *LuaError
		if errors.As(err, &le) {
			return []Value{NilValue(), le.Val}, nil
		}
		return []Value{NilValue(), s.internErrStr(err.Error())}, nil
	}
	if hasEnv {
		s.setLoadedEnv(fn, s.nativeArgSlot(3, args[3]))
	}
	return []Value{fn}, nil
}

// CompileString compiles Lua 5.5.1 source text into a verified *bytecode.Proto while
// honoring the State's memory limit and shared nCcalls recursion budget.
func (s *State) CompileString(name, src string) (proto *bytecode.Proto, err error) {
	return s.compileTextLimited(name, src, nil)
}

// CompileReader streams Lua 5.5.1 source text from r into a verified *bytecode.Proto while
// honoring the State's memory limit and shared nCcalls recursion budget.
func (s *State) CompileReader(name string, r io.Reader) (proto *bytecode.Proto, err error) {
	if r == nil {
		return nil, fmt.Errorf("cannot read %s: nil reader", name)
	}
	return s.compileTextLimited(name, "", r)
}

func (s *State) compileTextLimited(name, src string, r io.Reader) (proto *bytecode.Proto, err error) {
	cs := s.beginCompileScope()
	if s.memLimit <= 0 && r == nil {
		defer func() {
			err = s.endCompileScope(cs, err, true)
		}()
		return s.compileText(name, src, nil, false, false, false, nil, nil)
	}
	var temp tempMemTracker
	defer func() {
		temp.release(s)
		err = s.endCompileScope(cs, err, true)
	}()
	var checkGC func() error
	if r != nil {
		checkGC = s.gcCheckAtCur
	}
	return s.compileText(name, src, r, false, false, false, func(n int64) error {
		return temp.set(s, n)
	}, checkGC)
}

// LoadChunk loads a text or binary Lua 5.5.1 chunk from raw bytes, stripping UTF-8 BOM
// and an initial '#' comment line per Lua 5.5 lauxlib.c:luaL_loadfilex.
func (s *State) LoadChunk(data []byte, chunkName string) (Value, error) {
	data = stripBOMAndShebang(data)
	v, err := s.loadChunkBytes(data, chunkName, "bt", NilValue(), false)
	return v, s.materializeLuaError(err)
}

// LoadTextChunk loads a text-only Lua 5.5.1 chunk from raw bytes without stripping BOM or '#'
// (matching PUC-Rio luaL_loadbufferx(..., "t") used by lua.c -e, LUA_INIT, and REPL).
func (s *State) LoadTextChunk(data []byte, chunkName string) (Value, error) {
	v, err := s.loadChunkBytes(data, chunkName, "t", NilValue(), false)
	return v, s.materializeLuaError(err)
}

// LoadChunkReader streams a text or binary Lua 5.5.1 chunk from r without materializing
// the entire input buffer in memory, stripping UTF-8 BOM and an initial '#' comment line.
func (s *State) LoadChunkReader(r io.Reader, chunkName string) (Value, error) {
	if r == nil {
		return NilValue(), WrapFileError(fmt.Errorf("cannot read %s: nil reader", chunkName))
	}
	v, err := s.loadChunkReader(r, chunkName, "bt", NilValue(), false, true, false)
	return v, s.materializeLuaError(err)
}

func stripBOMAndShebang(data []byte) []byte {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if len(data) > 0 && data[0] == '#' {
		if nl := bytes.IndexByte(data, '\n'); nl < 0 {
			return nil
		} else if nl+1 < len(data) && data[nl+1] == 0x1b {
			// Binary chunk immediately following "#...\n"
			return data[nl+1:]
		} else {
			// Text chunk: keep the '\n' so line numbers stay accurate (line 2 stays line 2)
			return data[nl:]
		}
	}
	return data
}

// prepareFileLoad mirrors lauxlib.c:821-835 (luaL_loadfilex): interns and roots the
// canonical chunk name ("=stdin" or "@fname") on the active native frame (or host GC check)
// and runs luaC_checkGC BEFORE os.Open so finalizers run prior to filesystem open and see
// the canonical filename slot.
func (s *State) prepareFileLoad(fname string, hasFname bool) (openPath, chunkName string, pop func(), err error) {
	chunkName = "=stdin"
	if hasFname {
		openPath = cStringPrefix(fname)
		chunkName = "@" + openPath
	}
	cnLS, ierr := s.InternKey(chunkName)
	if ierr != nil {
		return "", "", nil, ierr
	}
	cnVal := StringValue(cnLS)
	th := s.cur()
	if th != nil && th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative {
		if th.top >= th.stackLen {
			if serr := s.ensureStackWithRoots(th, th.top+1, cnVal, nil); serr != nil {
				return "", "", nil, serr
			}
		}
		fnameSlot := th.top
		th.stackSlice(s.arena)[fnameSlot] = cnVal
		th.top = fnameSlot + 1
		pop = func() {
			if !s.IsClosed() && fnameSlot < th.top && fnameSlot < th.stackLen {
				th.stackSlice(s.arena)[fnameSlot] = NilValue()
				if th.top == fnameSlot+1 {
					th.top = fnameSlot
				}
			}
		}
		if gerr := s.gcCheckAtCur(); gerr != nil {
			pop()
			return "", "", nil, gerr
		}
		if nv := th.stackSlice(s.arena)[fnameSlot]; nv != cnVal {
			if nv.IsString() {
				chunkName = cStringPrefix(s.strVal(nv))
			} else {
				chunkName = cStringPrefix(s.FormatValue(nv))
			}
		}
		return openPath, chunkName, pop, nil
	}
	if gerr := s.gcCheckWithVal(cnVal); gerr != nil {
		return "", "", nil, gerr
	}
	return openPath, chunkName, nil, nil
}

// loadDisplayName mirrors lauxlib.c:776 (lua_tostring(L, fnameindex) + 1): strips the
// leading chunk-source marker byte ('@', '=', or any mutated first byte) when non-empty.
func loadDisplayName(chunkName, fallback string) string {
	if len(chunkName) > 0 {
		return chunkName[1:]
	}
	return fallback
}

// loadOpenedFile shares prepareFileLoad, os.Open/StdinReader selection, defer Close, and
// loadChunkReader between host (*State).LoadFile and Lua loadfile/dofile/require.
func (s *State) loadOpenedFile(fname string, hasFname bool, mode string) (fn Value, displayName string, openErr error, err error) {
	openPath, chunkName, pop, err := s.prepareFileLoad(fname, hasFname)
	if err != nil {
		return NilValue(), "", nil, err
	}
	if pop != nil {
		defer pop()
	}
	displayName = loadDisplayName(chunkName, openPath)
	var r io.Reader
	if !hasFname {
		// Pass io.stdin's *bufio.Reader directly so loadChunkReader reuses its buffer without
		// creating a second read-ahead buffer that would consume bytes past the chunk.
		r = s.StdinReader()
	} else {
		f, oerr := os.Open(openPath)
		if oerr != nil {
			return NilValue(), displayName, oerr, nil
		}
		defer f.Close()
		r = f
	}
	fn, err = s.loadChunkReader(r, chunkName, mode, NilValue(), false, true, false)
	return fn, displayName, nil, err
}

// LoadFile runs luaL_loadfilex's pre-open filename interning and GC check before opening path,
// then streams it as a Lua 5.5.1 text or binary chunk (stripping UTF-8 BOM and initial '#' line).
func (s *State) LoadFile(path string) (Value, error) {
	fn, displayName, openErr, err := s.loadOpenedFile(path, true, "bt")
	if openErr != nil {
		return NilValue(), WrapFileError(fmt.Errorf("cannot open %s: %w", displayName, openErr))
	}
	return fn, s.materializeLuaError(err)
}

// loadFileChunk opens fname (or StdinReader when !hasFname) and loads it with mode,
// shared by nativeLoadFile (including dofile) and nativeSearcherLua without touching caller slots.
func (s *State) loadFileChunk(fname string, hasFname bool, mode string) (Value, Value, error) {
	fn, displayName, openErr, err := s.loadOpenedFile(fname, hasFname, mode)
	if openErr != nil {
		return NilValue(), s.internErrStr(fmt.Sprintf("cannot open %s: %s", displayName, pathErrReason(openErr))), nil
	}
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			return NilValue(), NilValue(), err
		}
		var le *LuaError
		if errors.As(err, &le) {
			return NilValue(), le.Val, nil
		}
		var fre loadFileReadErr
		if errors.As(err, &fre) {
			target := displayName
			if target == "" {
				target = "stdin"
			}
			// Match lauxlib.c:853-857 (errno = 0; errfile(L, "read", fnameindex)).
			return NilValue(), s.internErrStr(fmt.Sprintf("cannot read %s", target)), nil
		}
		return NilValue(), s.internErrStr(err.Error()), nil
	}
	return fn, NilValue(), nil
}

func nativeLoadFile(s *State, args []Value) ([]Value, error) {
	// Match lbaselib.c:352-358 (luaB_loadfile): read optional filename (slot 1) BEFORE
	// mode (slot 2), pinning fname and mode with zero copy across subsequent work.
	fname, err := s.optStringArg(args, 0, "", "loadfile", false, NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	mode, err := s.optLoadMode(args, 1, "loadfile", fname.gcRan, fname.val)
	if err != nil {
		return nil, err
	}
	hasEnv := len(args) >= 3
	pin := s.pinTempValues(fname.val, mode.val, NilValue())
	fn, errVal, err := s.loadFileChunk(fname.str, fname.present, mode.str)
	pin.unpin(s)
	if err != nil {
		return nil, err
	}
	if fn.IsNil() {
		return []Value{NilValue(), errVal}, nil
	}
	if hasEnv {
		s.setLoadedEnv(fn, s.nativeArgSlot(2, args[2]))
	}
	return []Value{fn}, nil
}

// --- io library ---

var (
	stdFileMethodFuncs = [...]NativeFunc{
		{Name: "read", Fn: nativeFileRead},
		{Name: "write", Fn: nativeFileWrite},
		{Name: "close", Fn: nativeFileClose},
		{Name: "flush", Fn: nativeFileFlush},
		{Name: "seek", Fn: nativeFileSeek},
		{Name: "lines", Fn: nativeFileLines},
		{Name: "setvbuf", Fn: nativeFileSetvbuf},
	}
	stdFileMetaFuncs = [...]NativeFunc{
		{Name: "__tostring", Fn: nativeFileToString},
		{Name: "__close", Fn: nativeFileGCClose},
		{Name: "__gc", Fn: nativeFileGCClose},
	}
	stdIOFuncs = [...]NativeFunc{
		{Name: "open", Fn: nativeIOOpen},
		{Name: "close", Fn: nativeIOClose},
		{Name: "input", Fn: nativeIOInput},
		{Name: "output", Fn: nativeIOOutput},
		{Name: "read", Fn: nativeIORead},
		{Name: "write", Fn: nativeIOWrite},
		{Name: "flush", Fn: nativeIOFlush},
		{Name: "lines", Fn: nativeIOLines},
		{Name: "tmpfile", Fn: nativeIOTmpfile},
		{Name: "type", Fn: nativeIOType},
		{Name: "popen", Fn: nativeIOPopen},
	}
	stdOSFuncs = [...]NativeFunc{
		{Name: "clock", Fn: nativeOSClock},
		{Name: "time", Fn: nativeOSTime},
		{Name: "difftime", Fn: nativeOSDiffTime},
		{Name: "date", Fn: nativeOSDate},
		{Name: "getenv", Fn: nativeOSGetEnv},
		{Name: "remove", Fn: nativeOSRemove},
		{Name: "rename", Fn: nativeOSRename},
		{Name: "tmpname", Fn: nativeOSTmpName},
		{Name: "setlocale", Fn: nativeOSSetLocale},
		{Name: "execute", Fn: nativeOSExecute},
		{Name: "exit", Fn: nativeOSExit},
	}
)

func (s *State) initIOLib() *Table {
	fileMT, err := s.NewTable(0, 12)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(fileMT)); err != nil {
		s.memExceeded = true
		return nil
	}

	fileMethods, err := s.NewTable(0, 10)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(TableValue(fileMethods)); err != nil {
		s.memExceeded = true
		return nil
	}

	s.registerStaticFuncs(fileMethods, stdFileMethodFuncs[:])
	if s.memExceeded {
		return nil
	}

	fileMT.RawSetStr(s, s.intern.tms[TMIndex], TableValue(fileMethods))
	if s.memExceeded {
		return nil
	}
	if err := s.rawSetStrStr(fileMT, "__name", "FILE*"); err != nil {
		s.memExceeded = true
		return nil
	}
	s.registerStaticFuncs(fileMT, stdFileMetaFuncs[:])
	if s.memExceeded {
		return nil
	}

	// Allocate std stream userdata without attaching fileMT or registering __gc finalizers
	// until all fallible I/O setup succeeds, so OOM rollback cannot leave pending finalizers
	// pointing at reverted native descriptors.
	stdinUD, err := s.newFileUD(&luaFile{f: os.Stdin, isStd: true})
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(stdinUD); err != nil {
		s.memExceeded = true
		return nil
	}
	stdoutUD, err := s.newFileUD(&luaFile{f: os.Stdout, isStd: true})
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(stdoutUD); err != nil {
		s.memExceeded = true
		return nil
	}
	stderrUD, err := s.newFileUD(&luaFile{f: os.Stderr, isStd: true})
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(stderrUD); err != nil {
		s.memExceeded = true
		return nil
	}
	if s.memExceeded {
		return nil
	}

	ioTbl, err := s.NewTable(0, 16)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	if err := s.PinTemp(TableValue(ioTbl)); err != nil {
		s.memExceeded = true
		return nil
	}
	for _, entry := range [...]struct {
		name string
		val  Value
	}{
		{"stdin", stdinUD},
		{"stdout", stdoutUD},
		{"stderr", stderrUD},
	} {
		k, err := s.Intern(entry.name)
		if err != nil {
			s.memExceeded = true
			return nil
		}
		ioTbl.RawSetStr(s, k, entry.val)
		if s.memExceeded {
			return nil
		}
	}
	s.registerStaticFuncs(ioTbl, stdIOFuncs[:])
	if s.memExceeded {
		return nil
	}

	// Infallible commit: attach fileMT and register finalizers once all fallible work succeeded.
	fileMT.markProto(s)
	s.fileMetaRef = fileMT.self
	for _, ud := range [...]Value{stdinUD, stdoutUD, stderrUD} {
		u := s.asUserdata(ud)
		u.metaRef = fileMT.self
		s.registerFinalizable(u.self, fileMT)
	}
	s.stdinRef = stdinUD.Ref()
	s.stdoutRef = stdoutUD.Ref()
	s.stderrRef = stderrUD.Ref()
	s.defaultInputRef = stdinUD.Ref()
	s.defaultOutputRef = stdoutUD.Ref()
	return ioTbl
}

func (s *State) openFilesMetaBytes() int64 {
	return int64(cap(s.openFiles)) * openFilePtrBytes
}

func (s *State) openFilesGrowMetaDelta() int64 {
	if len(s.openFiles) < cap(s.openFiles) {
		return 0
	}
	newCap := max(cap(s.openFiles)*2, 8)
	return int64(newCap-cap(s.openFiles)) * openFilePtrBytes
}

func (s *State) appendOpenFileInTx(tx *arena.ReserveTx, fi *fileInner) error {
	if len(s.openFiles) == cap(s.openFiles) {
		newCap := max(cap(s.openFiles)*2, 8)
		delta := int64(newCap-cap(s.openFiles)) * openFilePtrBytes
		if err := s.commitMetadataInTx(tx, delta); err != nil {
			return err
		}
		next := make([]*fileInner, len(s.openFiles), newCap)
		copy(next, s.openFiles)
		s.openFiles = next
	}
	s.openFiles = append(s.openFiles, fi)
	return nil
}

func (s *State) beginFileUDTx(isStd, hasWriter bool, ownedGoBytes int64, roots []Value) (arena.ReserveTx, error) {
	if !s.allocCanFail() {
		return arena.ReserveTx{}, nil
	}
	var sizes [1]int
	sizes[0] = int(unsafe.Sizeof(Userdata{}))
	var extra int64
	if !isStd {
		extra = safeAddInt64(luaFileStructBytes, ownedGoBytes)
		if hasWriter {
			extra = safeAddInt64(extra, 4096)
		}
		extra = safeAddInt64(extra, s.openFilesGrowMetaDelta())
	}
	return s.beginReplaceTx(sizes[:], nil, extra, 0, 1, NilValue(), NilValue(), NilValue(), roots)
}

func closeUnregisteredFile(lf *luaFile) {
	if lf == nil || lf.isStd {
		return
	}
	if lf.f != nil {
		_ = lf.f.Close()
		lf.f = nil
	}
	if lf.cmd != nil {
		if lf.cmd.Process != nil {
			_ = lf.cmd.Process.Kill()
		}
		_ = lf.cmd.Wait()
		lf.cmd = nil
	}
	if lf.removePath != "" {
		_ = os.Remove(lf.removePath)
		lf.removePath = ""
	}
	lf.w = nil
	lf.r = nil
	lf.ownedGoBytes = 0
}

func (s *State) allocFileUDInTx(tx *arena.ReserveTx, lf *luaFile) (Value, error) {
	h, herr := s.goRefs.AllocInTx(tx, lf)
	if herr != nil {
		return NilValue(), s.memError()
	}
	ref, err := s.collector.AllocInTx(tx, int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
	if err != nil {
		s.goRefs.Free(h)
		return NilValue(), s.memError()
	}
	u := arena.AsSmall[Userdata](s.arena, ref)
	u.hdr.Flags |= udFlagInternal
	u.self = ref
	u.dataRef = h
	if !lf.isStd {
		u.metaRef = s.fileMetaRef
		fi := &fileInner{f: lf.f, w: lf.w, cmd: lf.cmd, removePath: lf.removePath}
		if err := s.appendOpenFileInTx(tx, fi); err != nil {
			u.dataRef = arena.NullGoHandle
			s.goRefs.Free(h)
			return NilValue(), err
		}
		if err := s.addExtraMemInTx(tx, lf.memBytes(), true); err != nil {
			s.openFiles[len(s.openFiles)-1] = nil
			s.openFiles = s.openFiles[:len(s.openFiles)-1]
			u.dataRef = arena.NullGoHandle
			s.goRefs.Free(h)
			return NilValue(), err
		}
		lf.inner = fi
		lf.cleanup = runtime.AddCleanup(lf, cleanupFileInner, fi)
		if len(s.openFiles)&63 == 0 {
			s.compactOpenFiles()
		}
		if mt := s.fileMeta(); mt != nil {
			s.registerFinalizable(u.self, mt)
		}
	}
	s.armGCCheck()
	return UserdataValue(u), nil
}

func (s *State) allocFileUDRetry(tx *arena.ReserveTx, lf *luaFile, roots []Value) (Value, error) {
	v, err := s.allocFileUDInTx(tx, lf)
	if err == nil || !s.hasMemResource || (tx != nil && tx.GCTried()) {
		return v, err
	}
	if tx != nil {
		tx.Release(&s.mem)
	}
	if !s.tryEmergencyGCWithRoots(NilValue(), NilValue(), NilValue(), roots) {
		return NilValue(), err
	}
	ntx, berr := s.beginFileUDTx(lf.isStd, lf.w != nil, int64(len(lf.removePath))+lf.ownedGoBytes, roots)
	if berr != nil {
		return NilValue(), berr
	}
	defer ntx.Release(&s.mem)
	return s.allocFileUDInTx(&ntx, lf)
}

func (s *State) newFileUD(lf *luaFile) (Value, error) {
	tx, err := s.beginFileUDTx(lf.isStd, lf.w != nil, int64(len(lf.removePath))+lf.ownedGoBytes, nil)
	if err != nil {
		closeUnregisteredFile(lf)
		return NilValue(), err
	}
	defer tx.Release(&s.mem)
	v, err := s.allocFileUDRetry(&tx, lf, nil)
	if err != nil {
		closeUnregisteredFile(lf)
		return NilValue(), err
	}
	return v, nil
}

func (s *State) compactOpenFiles() {
	if len(s.openFiles) == 0 {
		return
	}
	kept := s.openFiles[:0]
	for _, fi := range s.openFiles {
		if !fi.isClosed() {
			kept = append(kept, fi)
		}
	}
	clear(s.openFiles[len(kept):])
	s.openFiles = kept
	oldCap := cap(s.openFiles)
	if len(kept) == 0 {
		s.openFiles = nil
		if oldCap > 0 {
			s.mem.AdjustMetadata(-int64(oldCap) * openFilePtrBytes)
		}
		return
	}
	if oldCap >= 32 && len(kept) <= oldCap>>2 {
		targetCap := max(nextPow2Cap(len(kept)), 16)
		next := make([]*fileInner, len(kept), targetCap)
		copy(next, kept)
		s.openFiles = next
		s.mem.AdjustMetadata(int64(targetCap-oldCap) * openFilePtrBytes)
	}
}

func (s *State) flushOpenFiles() {
	for i := len(s.openFiles) - 1; i >= 0; i-- {
		_ = s.openFiles[i].flush()
	}
	if s.arena == nil || s.goRefs == nil {
		return
	}
	flushUDRef := func(ref arena.ObjRef) {
		if ref == arena.NullRef || !s.arena.IsLive(ref) || s.arena.Header(ref).Kind != gcKindUserdata {
			return
		}
		u := arena.AsSmall[Userdata](s.arena, ref)
		if lf, ok := s.internalUserdataData[*luaFile](u); ok && lf != nil && !lf.closed {
			_ = lf.flushWriter()
		}
	}
	flushUDRef(s.defaultOutputRef)
	flushUDRef(s.stdoutRef)
	flushUDRef(s.stderrRef)
}

func (s *State) closeOpenFiles() {
	for i := len(s.openFiles) - 1; i >= 0; i-- {
		_ = s.openFiles[i].flushAndClose()
	}
	oldCap := cap(s.openFiles)
	s.openFiles = nil
	if oldCap > 0 && !s.IsClosed() {
		s.mem.AdjustMetadata(-int64(oldCap) * openFilePtrBytes)
	}
}

func (s *State) asLuaFile(v Value) (*luaFile, bool) {
	return s.internalUserdataData[*luaFile](s.AsUserdata(v))
}

// pathErrReason extracts the underlying strerror text from Go's *os.PathError.
func pathErrReason(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// formatOSErr strips Go's *os.PathError / *os.LinkError operation verb prefix ("open ", "remove ", etc.)
// to match PUC-Rio Lua's luaL_fileresult ("filename: strerror").
func formatOSErr(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		if pe.Path != "" {
			return fmt.Sprintf("%s: %s", pe.Path, pe.Err.Error())
		}
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		if le.Old != "" {
			return fmt.Sprintf("%s: %s", le.Old, le.Err.Error())
		}
		return le.Err.Error()
	}
	return err.Error()
}

func ioFail(s *State, err error) ([]Value, error) {
	code := int64(1)
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		code = int64(errno)
	}
	ls, ierr := s.Intern(formatOSErr(err))
	if ierr != nil {
		return nil, ierr
	}
	return []Value{NilValue(), StringValue(ls), IntValue(code)}, nil
}

func isValidIOMode(mode string) bool {
	if mode == "" {
		return false
	}
	if mode[0] != 'r' && mode[0] != 'w' && mode[0] != 'a' {
		return false
	}
	rest := mode[1:]
	if len(rest) > 0 && rest[0] == '+' {
		rest = rest[1:]
	}
	if len(rest) > 0 && rest[0] == 'b' {
		rest = rest[1:]
	}
	return len(rest) == 0
}

func openFileWithMode(filename, mode string) (*luaFile, error) {
	m := strings.TrimSuffix(mode, "b")
	var flag int
	switch m {
	case "r":
		flag = os.O_RDONLY
	case "w":
		flag = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	case "a":
		flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	case "r+":
		flag = os.O_RDWR
	case "w+":
		flag = os.O_RDWR | os.O_CREATE | os.O_TRUNC
	case "a+":
		flag = os.O_RDWR | os.O_CREATE | os.O_APPEND
	default:
		return nil, fmt.Errorf("invalid mode '%s'", mode)
	}
	// Clone filename because os.File retains the Go string for later PathError diagnostics
	// independently of Lua Arena string lifetimes.
	f, err := os.OpenFile(strings.Clone(filename), flag, 0o666)
	if err != nil {
		return nil, err
	}
	lf := &luaFile{f: f, ownedGoBytes: int64(len(filename))}
	if m != "r" {
		// Match C stdio default full buffering (_IOFBF) for writable files.
		lf.bufMode = bufModeFull
		lf.w = bufio.NewWriterSize(f, 4096)
	}
	return lf, nil
}

func nativeIOOpen(s *State, args []Value) ([]Value, error) {
	filename, err := s.checkStringArg(args, 0, "open")
	if err != nil {
		return nil, err
	}
	mode := "r"
	if len(args) >= 2 && !args[1].IsNil() {
		modeView, ok := s.stringArgView(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'open' (string expected, got %s)", s.objTypeName(args[1]))
		}
		mode = modeView
	}
	if !isValidIOMode(mode) {
		return nil, fmt.Errorf("bad argument #2 to 'open' (invalid mode)")
	}
	hasWriter := strings.TrimSuffix(mode, "b") != "r"
	tx, err := s.beginFileUDTx(false, hasWriter, int64(len(filename)), args[:1])
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	filename, _ = s.stringArgView(args[0])
	lf, err := openFileWithMode(filename, mode)
	if err != nil {
		tx.Release(&s.mem)
		return ioFail(s, err)
	}
	ud, err := s.allocFileUDRetry(&tx, lf, args[:1])
	if err != nil {
		closeUnregisteredFile(lf)
		return nil, err
	}
	return []Value{ud}, nil
}

func nativeIOClose(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nativeFileClose(s, []Value{s.defaultOutputVal()})
	}
	return nativeFileClose(s, []Value{args[0]})
}

func nativeIOInput(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{s.defaultInputVal()}, nil
	}
	if fname, ok := s.stringArgView(args[0]); ok {
		tx, err := s.beginFileUDTx(false, false, int64(len(fname)), args[:1])
		if err != nil {
			return nil, err
		}
		defer tx.Release(&s.mem)
		fname, _ = s.stringArgView(args[0])
		lf, err := openFileWithMode(fname, "r")
		if err != nil {
			return nil, fmt.Errorf("cannot open file '%s' (%v)", fname, err)
		}
		ud, err := s.allocFileUDRetry(&tx, lf, args[:1])
		if err != nil {
			closeUnregisteredFile(lf)
			return nil, err
		}
		s.defaultInputRef = ud.Ref()
		return []Value{ud}, nil
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'input' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	s.defaultInputRef = args[0].Ref()
	return []Value{args[0]}, nil
}

func nativeIOOutput(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{s.defaultOutputVal()}, nil
	}
	if fname, ok := s.stringArgView(args[0]); ok {
		tx, err := s.beginFileUDTx(false, true, int64(len(fname)), args[:1])
		if err != nil {
			return nil, err
		}
		defer tx.Release(&s.mem)
		fname, _ = s.stringArgView(args[0])
		lf, err := openFileWithMode(fname, "w")
		if err != nil {
			return nil, fmt.Errorf("cannot open file '%s' (%v)", fname, err)
		}
		ud, err := s.allocFileUDRetry(&tx, lf, args[:1])
		if err != nil {
			closeUnregisteredFile(lf)
			return nil, err
		}
		s.defaultOutputRef = ud.Ref()
		return []Value{ud}, nil
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'output' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	s.defaultOutputRef = args[0].Ref()
	return []Value{args[0]}, nil
}

func nativeIORead(s *State, args []Value) ([]Value, error) {
	inVal := s.defaultInputVal()
	if lf, ok := s.asLuaFile(inVal); !ok || lf.closed {
		return nil, fmt.Errorf("default input file is closed")
	}
	all := make([]Value, 1+len(args))
	all[0] = inVal
	copy(all[1:], args)
	return nativeFileRead(s, all)
}

func nativeIOWrite(s *State, args []Value) ([]Value, error) {
	outVal := s.defaultOutputVal()
	if lf, ok := s.asLuaFile(outVal); !ok || lf.closed {
		return nil, fmt.Errorf("default output file is closed")
	}
	all := make([]Value, 1+len(args))
	all[0] = outVal
	copy(all[1:], args)
	return nativeFileWrite(s, all)
}

func nativeIOFlush(s *State, _ []Value) ([]Value, error) {
	return nativeFileFlush(s, []Value{s.defaultOutputVal()})
}

func nativeIOTmpfile(s *State, _ []Value) ([]Value, error) {
	nameEst := int64(len(os.TempDir()) + 32)
	if runtime.GOOS == "windows" {
		nameEst *= 2 // both os.File.Name() and removePath retain the path
	}
	tx, err := s.beginFileUDTx(false, true, nameEst, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	f, err := os.CreateTemp("", "moelua-tmp-*")
	if err != nil {
		tx.Release(&s.mem)
		return ioFail(s, err)
	}
	var remPath string
	if os.Remove(f.Name()) != nil {
		// On Windows, unlinking an open handle fails; record path to remove on close/cleanup.
		remPath = f.Name()
	}
	lf := &luaFile{
		f:            f,
		w:            bufio.NewWriter(f),
		bufMode:      bufModeFull,
		removePath:   remPath,
		ownedGoBytes: int64(len(f.Name())),
	}
	ud, err := s.allocFileUDRetry(&tx, lf, nil)
	if err != nil {
		closeUnregisteredFile(lf)
		return nil, err
	}
	return []Value{ud}, nil
}

func nativeIOType(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'io.type'")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return []Value{NilValue()}, nil
	}
	if lf.closed {
		str6, err := s.Intern("closed file")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str6)}, nil
	}
	str7, err := s.Intern("file")
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str7)}, nil
}

func shellCommand(cmdStr string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/C", cmdStr)
	}
	return exec.Command("/bin/sh", "-c", cmdStr)
}

func (s *State) inheritedStdStreams(cmd *exec.Cmd) {
	cmd.Stdin = os.Stdin
	if s.out != nil {
		cmd.Stdout = s.out
	} else {
		cmd.Stdout = os.Stdout
	}
	if s.errOut != nil {
		cmd.Stderr = s.errOut
	} else {
		cmd.Stderr = os.Stderr
	}
}

func execResult(s *State, err error) ([]Value, error) {
	if err == nil {
		str8, err := s.Intern("exit")
		if err != nil {
			return nil, err
		}
		return []Value{TrueValue(), StringValue(str8), IntValue(0)}, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		kind, code := execExitInfo(ee)
		str9, err := s.Intern(kind)
		if err != nil {
			return nil, err
		}
		return []Value{NilValue(), StringValue(str9), IntValue(code)}, nil
	}
	str10, err := s.Intern("exit")
	if err != nil {
		return nil, err
	}
	return []Value{NilValue(), StringValue(str10), IntValue(1)}, nil
}

func validPopenMode(mode string) bool {
	if runtime.GOOS == "windows" {
		switch mode {
		case "r", "w", "rb", "rt", "wb", "wt":
			return true
		}
		return false
	}
	return mode == "r" || mode == "w"
}

func nativeIOPopen(s *State, args []Value) ([]Value, error) {
	prog, err := s.checkStringArg(args, 0, "popen")
	if err != nil {
		return nil, err
	}
	mode := "r"
	if len(args) >= 2 && !args[1].IsNil() {
		modeView, ok := s.stringArgView(args[1])
		if !ok {
			return nil, fmt.Errorf("bad argument #2 to 'popen' (string expected, got %s)", s.objTypeName(args[1]))
		}
		mode = modeView
		if !validPopenMode(mode) {
			return nil, fmt.Errorf("bad argument #2 to 'popen' (invalid mode)")
		}
	}
	pipeOwned := safeAddInt64(execCmdBaseBytes, int64(len(prog)))
	tx, err := s.beginFileUDTx(false, false, pipeOwned, args[:1])
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	prog, _ = s.stringArgView(args[0])
	// Flush buffered output streams before spawning the child process
	// (matches Lua 5.5 liolib.c:l_popen calling fflush(NULL) before popen).
	s.flushOpenFiles()
	// Clone prog because exec.Cmd persists on luaFile across GC cycles until close/Wait.
	cmd := shellCommand(strings.Clone(prog))
	s.inheritedStdStreams(cmd)
	var f *os.File
	if mode[0] == 'w' {
		pr, pw, perr := os.Pipe()
		if perr != nil {
			tx.Release(&s.mem)
			return ioFail(s, perr)
		}
		cmd.Stdin = pr
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			tx.Release(&s.mem)
			return ioFail(s, err)
		}
		_ = pr.Close()
		f = pw
	} else {
		pr, pw, perr := os.Pipe()
		if perr != nil {
			tx.Release(&s.mem)
			return ioFail(s, perr)
		}
		cmd.Stdout = pw
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			tx.Release(&s.mem)
			return ioFail(s, err)
		}
		_ = pw.Close()
		f = pr
	}
	lf := &luaFile{f: f, cmd: cmd, ownedGoBytes: pipeOwned}
	ud, err := s.allocFileUDRetry(&tx, lf, args[:1])
	if err != nil {
		closeUnregisteredFile(lf)
		return nil, err
	}
	return []Value{ud}, nil
}

func nativeFileToString(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to '__tostring' (FILE* expected)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		ls, err := s.Intern(s.FormatValue(args[0]))
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	if lf.closed {
		str11, err := s.Intern("file (closed)")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str11)}, nil
	}
	ls, err := s.Intern(fmt.Sprintf("file (%p)", lf))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func (s *State) closeFileUD(fileVal Value, lf *luaFile) error {
	freed := lf.memBytes()
	err := lf.closeFile()
	if fileVal.IsUserdata() {
		u := s.asUserdata(fileVal)
		if !u.dataRef.IsNull() && s.goRefs != nil {
			s.goRefs.Set(u.dataRef, closedLuaFile)
		}
	}
	if freed > 0 {
		s.subExtraMem(freed)
	}
	return err
}

func nativeFileClose(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'close' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'close' (FILE* expected)")
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if lf.isStd {
		// Per Lua 5.5 liolib.c:io_noclose: returns exactly 2 values (fail, "cannot close standard file").
		str12, err := s.Intern("cannot close standard file")
		if err != nil {
			return nil, err
		}
		return []Value{NilValue(), StringValue(str12)}, nil
	}
	isPipe := lf.cmd != nil
	err := s.closeFileUD(args[0], lf)
	if isPipe {
		return execResult(s, err)
	}
	if err != nil {
		return ioFail(s, err)
	}
	return []Value{TrueValue()}, nil
}

func nativeFileGCClose(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to '__gc' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to '__gc' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if !lf.closed && !lf.isStd {
		_ = s.closeFileUD(args[0], lf)
	}
	return nil, nil
}

func nativeFileFlush(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'flush' (FILE* expected)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'flush' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
	if lf.r != nil {
		// Synchronize the underlying fd offset with the logical reader position
		// and invalidate buffered read-ahead bytes on seekable streams (matching
		// POSIX fflush on seekable input streams). Non-seekable streams (pipes/stdin)
		// return ESPIPE/EINVAL and keep their unread buffered data intact.
		if _, err := lf.f.Seek(-int64(lf.r.Buffered()), io.SeekCurrent); err == nil {
			lf.r.Reset(lf.f)
		}
	}
	return []Value{TrueValue()}, nil
}

func nativeFileSetvbuf(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'setvbuf' (FILE* expected)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'setvbuf' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if len(args) < 2 || (!args[1].IsString() && !args[1].IsNumber()) {
		got := "no value"
		if len(args) >= 2 {
			got = s.objTypeName(args[1])
		}
		return nil, fmt.Errorf("bad argument #2 to 'setvbuf' (string expected, got %s)", got)
	}
	mode := s.FormatValue(args[1])
	switch mode {
	case "no", "full", "line":
	default:
		return nil, fmt.Errorf("bad argument #2 to 'setvbuf' (invalid option '%s')", mode)
	}
	sz := int64(4096)
	if len(args) >= 3 && !args[2].IsNil() {
		number := s.coerceNumber(args[2])
		v, ok := number.ToInt()
		if !ok {
			if number.IsFloat() {
				return nil, fmt.Errorf("bad argument #3 to 'setvbuf' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #3 to 'setvbuf' (number expected, got %s)", s.objTypeName(args[2]))
		}
		if v > 0 {
			sz = v
		}
	}
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
	const maxSetVBufSize = int64(math.MaxInt)
	oldSz := int64(0)
	if lf.w != nil {
		oldSz = int64(lf.w.Size())
	}
	switch mode {
	case "no":
		lf.bufMode = bufModeNo
		lf.w = nil
		if oldSz > 0 {
			s.subExtraMem(oldSz)
		}
	case "full", "line":
		if sz > maxSetVBufSize {
			if s.memLimit > 0 {
				return nil, s.memError()
			}
			return nil, fmt.Errorf("bad argument #3 to 'setvbuf' (buffer size too large)")
		}
		delta := sz - oldSz
		if delta > 0 && s.memLimit > 0 {
			if err := s.checkMem(delta); err != nil {
				return nil, err
			}
		}
		if mode == "full" {
			lf.bufMode = bufModeFull
		} else {
			lf.bufMode = bufModeLine
		}
		lf.w = nil
		lf.w = bufio.NewWriterSize(lf.f, int(sz))
		if delta > 0 {
			s.addExtraMem(delta, true)
		} else if delta < 0 {
			s.subExtraMem(-delta)
		}
	}
	if lf.inner != nil {
		lf.inner.mu.Lock()
		lf.inner.w = lf.w
		lf.inner.mu.Unlock()
	}
	return []Value{TrueValue()}, nil
}

func (s *State) methodArgNum(n int) int {
	th := s.cur()
	if th != nil && th.nframe > 0 {
		if _, nw := s.funcNameFromCall(th, th.nframe-1); nw == "method" {
			return n - 1
		}
	}
	return n
}

func nativeFileSeek(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'seek' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok || lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
	whence := io.SeekCurrent
	offset := int64(0)
	if len(args) >= 2 && !args[1].IsNil() {
		opt := s.FormatValue(args[1])
		switch opt {
		case "set":
			whence = io.SeekStart
		case "cur":
			whence = io.SeekCurrent
		case "end":
			whence = io.SeekEnd
		default:
			return nil, fmt.Errorf("bad argument #%d to 'seek' (invalid option '%s')", s.methodArgNum(2), opt)
		}
	}
	if len(args) >= 3 && !args[2].IsNil() {
		var ok bool

		offset, ok = s.CoerceInt(args[2])
		if !ok {
			return nil, fmt.Errorf("bad argument #%d to 'seek' (number expected)", s.methodArgNum(3))
		}
	}
	seekOffset := offset
	if lf.r != nil && whence == io.SeekCurrent {
		// Adjust underlying file position for buffered reader before seeking.
		seekOffset -= int64(lf.r.Buffered())
	}
	pos, err := lf.f.Seek(seekOffset, whence)
	if err != nil {
		return ioFail(s, err)
	}
	// Only discard buffered input after the underlying seek succeeds; reuse the
	// existing bufio.Reader buffer so repeated seek/read cycles do not re-charge memLimit.
	if lf.r != nil {
		lf.r.Reset(lf.f)
	}
	return []Value{IntValue(pos)}, nil
}

// ReadStdinLine reads one line from the State's original io.stdin reader (used by REPLs
// so interactive command reading shares buffering with io.stdin / default stdin reads
// without being redirected when Lua code calls io.input(file)).
func (s *State) ReadStdinLine() (string, error) {
	if lf, ok := s.stdinFile(); ok && !lf.closed && lf.f != nil {
		r, err := s.ensureFileReader(lf)
		if err != nil {
			return "", err
		}
		frag, rerr := r.ReadSlice('\n')
		if rerr == nil || errors.Is(rerr, io.EOF) {
			if len(frag) == 0 {
				return "", rerr
			}
			if s.memLimit > 0 {
				if merr := s.checkMem(int64(len(frag))); merr != nil {
					return "", merr
				}
			}
			return string(frag), rerr
		}
		if !errors.Is(rerr, bufio.ErrBufferFull) {
			return string(frag), rerr
		}
		var temp tempMemTracker
		b := tempByteBuf{temp: &temp}
		defer b.release(s)
		rerr = readLineSpill(s, r, frag, &b)
		if isMemError(rerr) {
			return "", rerr
		}
		if b.ext.Active() {
			return string(b.buf), rerr
		}
		return unsafe.String(unsafe.SliceData(b.buf), len(b.buf)), rerr
	}
	return "", io.EOF
}

// StdinReader returns the buffered io.Reader backing the State's original io.stdin
// so streaming script loads (`loadfile()`, `moelua -`) share buffering with earlier
// `io.read` calls without draining all of stdin into memory up front.
func (s *State) StdinReader() io.Reader {
	if lf, ok := s.stdinFile(); ok && !lf.closed && lf.f != nil {
		r, err := s.ensureFileReader(lf)
		if err != nil {
			return errReader{err: err}
		}
		return r
	}
	return bytes.NewReader(nil)
}

// ReadAllStdin reads all remaining bytes from the State's original io.stdin reader
// so stdin scripts (`moelua -` / piped stdin) consume any bytes buffered by earlier
// `-e` / `LUA_INIT` stdin reads instead of bypassing them.
func (s *State) ReadAllStdin() ([]byte, error) {
	if lf, ok := s.stdinFile(); ok && !lf.closed && lf.f != nil {
		r, err := s.ensureFileReader(lf)
		if err != nil {
			return nil, err
		}
		var temp tempMemTracker
		b := tempByteBuf{temp: &temp}
		defer b.release(s)
		if err := b.readFrom(s, r, -1, 4096); err != nil {
			return nil, err
		}
		if b.ext.Active() {
			return slices.Clone(b.buf), nil
		}
		return b.buf, nil
	}
	return nil, nil
}

// ioReadErr wraps an OS-level I/O error (distinct from bad-argument format errors).
type ioReadErr struct{ err error }

func (e ioReadErr) Error() string { return e.err.Error() }

// readLineSpill continues reading a line that overflowed bufio.Reader's buffer into b,
// returning nil, io.EOF, a VM memory error, or the underlying I/O error.
func readLineSpill(s *State, r *bufio.Reader, firstFrag []byte, b *tempByteBuf) error {
	if merr := b.appendBytes(s, firstFrag, 8192); merr != nil {
		return merr
	}
	for {
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 {
			if merr := b.appendBytes(s, frag, 8192); merr != nil {
				return merr
			}
		}
		if err == nil || errors.Is(err, io.EOF) {
			return err
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return err
	}
}

// readLineValue reads one line in bufio-sized fragments, taking the zero-copy ReadSlice
// fast path for lines fitting in bufio.Reader's buffer and tracking any spill buffer in
// State.mem.Temporary across s.Intern.
func readLineValue(s *State, r *bufio.Reader, keepNL bool) (Value, bool, error) {
	frag, err := r.ReadSlice('\n')
	if err == nil || errors.Is(err, io.EOF) {
		if len(frag) == 0 && errors.Is(err, io.EOF) {
			return NilValue(), false, nil
		}
		if !keepNL && len(frag) > 0 && frag[len(frag)-1] == '\n' {
			frag = frag[:len(frag)-1]
		}
		ls, ierr := s.Intern(unsafe.String(unsafe.SliceData(frag), len(frag)))
		if ierr != nil {
			return NilValue(), false, ierr
		}
		return StringValue(ls), true, nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		return NilValue(), false, ioReadErr{err}
	}
	var temp tempMemTracker
	b := tempByteBuf{
		temp:   &temp,
		maxLen: maxLuaStringLen,
	}
	defer b.release(s)
	if rerr := readLineSpill(s, r, frag, &b); rerr != nil && !errors.Is(rerr, io.EOF) {
		if isMemError(rerr) {
			return NilValue(), false, rerr
		}
		return NilValue(), false, ioReadErr{rerr}
	}
	out := b.buf
	if !keepNL && len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	ls, ierr := s.Intern(unsafe.String(unsafe.SliceData(out), len(out)))
	if ierr != nil {
		return NilValue(), false, ierr
	}
	return StringValue(ls), true, nil
}

// readAllValue reads to EOF, reusing bufio.Reader's buffer directly with zero staging
// allocation for small reads (<= r.Size()) and spilling into an exact-capacity tempByteBuf
// tracked in State.mem.Temporary across s.Intern for larger streams.
func readAllValue(s *State, r *bufio.Reader) (Value, error) {
	peek, err := r.Peek(r.Size())
	if errors.Is(err, io.EOF) {
		ls, ierr := s.Intern(unsafe.String(unsafe.SliceData(peek), len(peek)))
		if ierr != nil {
			return NilValue(), ierr
		}
		if len(peek) > 0 {
			_, _ = r.Discard(len(peek))
		}
		return StringValue(ls), nil
	}
	if err != nil {
		if len(peek) > 0 {
			_, _ = r.Discard(len(peek))
		}
		return NilValue(), ioReadErr{err}
	}
	var temp tempMemTracker
	b := tempByteBuf{
		temp:   &temp,
		maxLen: maxLuaStringLen,
	}
	defer b.release(s)
	if merr := b.appendBytes(s, peek, len(peek)); merr != nil {
		return NilValue(), merr
	}
	_, _ = r.Discard(len(peek))
	if rerr := b.readFrom(s, r, -1, max(r.Size(), 4096)); rerr != nil {
		if isMemError(rerr) {
			return NilValue(), rerr
		}
		return NilValue(), ioReadErr{rerr}
	}
	ls, ierr := s.Intern(unsafe.String(unsafe.SliceData(b.buf), len(b.buf)))
	if ierr != nil {
		return NilValue(), ierr
	}
	return StringValue(ls), nil
}

func readFixedBytes(s *State, r *bufio.Reader, n int64) (Value, bool, error) {
	if n <= int64(r.Size()) {
		peek, err := r.Peek(int(n))
		if err != nil && !errors.Is(err, io.EOF) {
			if len(peek) > 0 {
				_, _ = r.Discard(len(peek))
			}
			return NilValue(), false, ioReadErr{err}
		}
		if len(peek) == 0 {
			return NilValue(), false, nil
		}
		ls, ierr := s.Intern(unsafe.String(unsafe.SliceData(peek), len(peek)))
		if ierr != nil {
			return NilValue(), false, ierr
		}
		_, _ = r.Discard(len(peek))
		return StringValue(ls), true, nil
	}
	var temp tempMemTracker
	b := tempByteBuf{
		temp:   &temp,
		maxLen: maxLuaStringLen,
	}
	defer b.release(s)
	if rerr := b.readFrom(s, r, n, min(int(n), 32768)); rerr != nil {
		if isMemError(rerr) {
			return NilValue(), false, rerr
		}
		return NilValue(), false, ioReadErr{rerr}
	}
	if len(b.buf) == 0 {
		return NilValue(), false, nil
	}
	ls, ierr := s.Intern(unsafe.String(unsafe.SliceData(b.buf), len(b.buf)))
	if ierr != nil {
		return NilValue(), false, ierr
	}
	return StringValue(ls), true, nil
}

func readOneItem(s *State, lf *luaFile, fmtArg Value) (Value, bool, error) {
	r, rerr := s.ensureFileReader(lf)
	if rerr != nil {
		return NilValue(), false, rerr
	}
	if fmtArg.IsNumber() {
		n, ok := fmtArg.ToInt()
		if !ok {
			return NilValue(), false, fmt.Errorf("number has no integer representation")
		}
		if n == 0 {
			_, err := r.Peek(1)
			if err != nil {
				if errors.Is(err, io.EOF) {
					return NilValue(), false, nil
				}
				return NilValue(), false, ioReadErr{err}
			}
			str13, err := s.Intern("")
			if err != nil {
				return NilValue(), false, err
			}
			return StringValue(str13), true, nil
		}
		if n < 0 {
			return NilValue(), false, fmt.Errorf("invalid read count")
		}
		const maxReadBytes = int64(maxLuaStringLen)
		if n > maxReadBytes {
			if s.memLimit > 0 {
				return NilValue(), false, s.memError()
			}
			return NilValue(), false, fmt.Errorf("resulting string too large")
		}
		if s.memLimit > 0 {
			if err := s.checkMem(n + int64(luaStringHeaderSize)); err != nil {
				return NilValue(), false, err
			}
		}
		return readFixedBytes(s, r, n)
	}
	if !fmtArg.IsString() {
		return NilValue(), false, fmt.Errorf("string expected, got %s", s.objTypeName(fmtArg))
	}
	spec := strings.TrimPrefix(s.strVal(fmtArg), "*")
	if len(spec) == 0 {
		return NilValue(), false, fmt.Errorf("invalid format")
	}
	switch spec[0] {
	case 'l', 'L':
		return readLineValue(s, r, spec[0] == 'L')
	case 'a':
		v, err := readAllValue(s, r)
		if err != nil {
			return NilValue(), false, err
		}
		return v, true, nil
	case 'n':
		return readLuaNumber(s, r)
	default:
		return NilValue(), false, fmt.Errorf("invalid format '%s'", spec)
	}
}

// readLuaNumber implements exact PUC-Rio Lua 5.5 liolib.c:read_number state machine.
func readLuaNumber(s *State, r *bufio.Reader) (Value, bool, error) {
	var cur byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return NilValue(), false, ioReadErr{err}
			}
			return NilValue(), false, nil
		}
		if b != ' ' && b != '\t' && b != '\n' && b != '\r' && b != '\f' && b != '\v' {
			cur = b
			break
		}
	}
	const maxNumLen = 200
	var buf [maxNumLen]byte
	n := 0
	eof := false
	overflow := false
	var readErr error
	nextChar := func() {
		b, err := r.ReadByte()
		if err != nil {
			if !errors.Is(err, io.EOF) && readErr == nil {
				readErr = err
			}
			eof = true
			cur = 0
		} else {
			cur = b
		}
	}
	test2 := func(set string) bool {
		if eof {
			return false
		}
		for i := 0; i < len(set); i++ {
			if cur == set[i] {
				if n >= maxNumLen {
					overflow = true
					return false
				}
				buf[n] = cur
				n++
				nextChar()
				return true
			}
		}
		return false
	}
	isHexDigit := func(c byte) bool {
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	}
	readDigits := func(hex bool) int {
		cnt := 0
		for !eof && ((hex && isHexDigit(cur)) || (!hex && cur >= '0' && cur <= '9')) {
			if n >= maxNumLen {
				return -1 // overflow
			}
			buf[n] = cur
			n++
			cnt++
			nextChar()
		}
		return cnt
	}

	test2("+-")
	hex := false
	count := 0
	if test2("0") {
		if test2("xX") {
			hex = true
		} else {
			count = 1
		}
	}
	d1 := readDigits(hex)
	if d1 < 0 {
		if !eof {
			_ = r.UnreadByte()
		}
		if readErr != nil {
			return NilValue(), false, ioReadErr{readErr}
		}
		return NilValue(), false, nil
	}
	count += d1
	if test2(".") {
		d2 := readDigits(hex)
		if d2 < 0 {
			if !eof {
				_ = r.UnreadByte()
			}
			if readErr != nil {
				return NilValue(), false, ioReadErr{readErr}
			}
			return NilValue(), false, nil
		}
		count += d2
	}
	if count > 0 {
		expSet := "eE"
		if hex {
			expSet = "pP"
		}
		if test2(expSet) {
			test2("+-")
			if d3 := readDigits(false); d3 <= 0 {
				if !eof {
					_ = r.UnreadByte()
				}
				if readErr != nil {
					return NilValue(), false, ioReadErr{readErr}
				}
				return NilValue(), false, nil
			}
		}
	}
	if !eof {
		_ = r.UnreadByte()
	}
	if readErr != nil {
		return NilValue(), false, ioReadErr{readErr}
	}
	if count == 0 || overflow {
		return NilValue(), false, nil
	}
	str := string(buf[:n])
	if iv, ok := luastdlib.StrToInt(str); ok {
		return IntValue(iv), true, nil
	}
	if fv, ok := luastdlib.StrToFloat(str); ok {
		return FloatValue(fv), true, nil
	}
	return NilValue(), false, nil
}

func nativeFileRead(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'read' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok || lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if lf.w != nil && lf.w.Buffered() > 0 {
		if err := lf.flushWriter(); err != nil {
			return ioFail(s, err)
		}
	}
	if _, err := s.ensureFileReader(lf); err != nil {
		return nil, err
	}
	fmts := args[1:]
	if len(fmts) == 0 {
		str14, err := s.Intern("l")
		if err != nil {
			return nil, err
		}
		v, _, err := readOneItem(s, lf, StringValue(str14))
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
				return ioFail(s, re.err)
			}
			return nil, err
		}
		return []Value{v}, nil
	}
	if len(fmts) == 1 {
		v, _, err := readOneItem(s, lf, fmts[0])
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
				return ioFail(s, re.err)
			}
			return nil, err
		}
		return []Value{v}, nil
	}
	if s.memLimit > 0 {
		if err := s.checkMem(int64(len(fmts)) * 16); err != nil {
			return nil, err
		}
	}
	// Root accumulated results on the active thread stack across subsequent readOneItem calls
	// so emergency GC triggered while reading later formats still accounts for earlier strings.
	th := s.cur()
	savedTop := th.top
	baseTop := s.luaFrameTop(th)
	if err := th.ensureStack(s, baseTop+len(fmts)+2); err != nil {
		return nil, err
	}
	written := 0
	okRet := false
	defer func() {
		if okRet {
			if written > 0 {
				fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
			}
			th.top = savedTop
		}
	}()
	for _, f := range fmts {
		v, ok, err := readOneItem(s, lf, f)
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
				okRet = true
				return ioFail(s, re.err)
			}
			return nil, err
		}
		th.stackSlice(s.arena)[baseTop+written] = v
		written++
		th.top = baseTop + written
		if !ok {
			break
		}
	}
	out := make([]Value, written)
	copy(out, th.stackSlice(s.arena)[baseTop:baseTop+written])
	okRet = true
	return out, nil
}

func nativeFileWrite(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'write' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok || lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	var totalBytes int64
	for i, a := range args[1:] {
		if !a.IsString() && !a.IsNumber() {
			return nil, fmt.Errorf("bad argument #%d to 'write' (string expected, got %s)", s.methodArgNum(i+2), s.objTypeName(a))
		}
		str := s.FormatValue(a)
		var n int
		var err error
		if lf.w == nil {
			n, err = lf.f.WriteString(str)
		} else {
			n, err = lf.w.WriteString(str)
			if err == nil && lf.bufMode == bufModeLine && strings.ContainsRune(str, '\n') {
				err = lf.w.Flush()
			}
		}
		totalBytes += int64(n)
		if err != nil {
			if lf.w != nil {
				totalBytes = max(0, totalBytes-int64(lf.w.Buffered()))
				lf.w.Reset(lf.f)
			}
			res, ferr := ioFail(s, err)
			if ferr != nil {
				return nil, ferr
			}
			return append(res, IntValue(totalBytes)), nil
		}
	}
	return []Value{args[0]}, nil
}

var linesIterDesc = NativeFunc{
	Name:        "io.lines_iter",
	Collectable: true,
	internal:    true,
	Fn:          nativeLinesIter,
}

func nativeLinesIter(s *State, _ []Value) ([]Value, error) {
	selfVal := s.currentNativeVal()
	if !selfVal.IsDynNative() {
		return nil, fmt.Errorf("file is already closed")
	}
	uvs := s.asArenaNative(selfVal).upvalsSlice(s.arena)
	if len(uvs) < 3 {
		return nil, fmt.Errorf("file is already closed")
	}
	curFileVal := uvs[0]
	curAutoClose := !uvs[2].IsFalsy()
	curFmts := uvs[3:]
	lf, ok := s.asLuaFile(curFileVal)
	if !ok || lf.closed {
		return nil, fmt.Errorf("file is already closed")
	}
	var argBuf [8]Value
	var callArgs []Value
	if 1+len(curFmts) <= len(argBuf) {
		callArgs = argBuf[:1+len(curFmts)]
	} else {
		callArgs = make([]Value, 1+len(curFmts))
	}
	callArgs[0] = curFileVal
	copy(callArgs[1:], curFmts)
	res, err := nativeFileRead(s, callArgs)
	if err != nil {
		return nil, err
	}
	if len(res) >= 2 && res[0].IsNil() && res[1].IsString() {
		// Propagate I/O error from f:lines() iterator (files.lua:386)!
		return nil, fmt.Errorf("%s", s.strVal(res[1]))
	}
	if len(res) == 0 || res[0].IsNil() {
		if curAutoClose && !lf.closed && !lf.isStd {
			_ = s.closeFileUD(curFileVal, lf)
		}
		return []Value{NilValue()}, nil
	}
	return res, nil
}

func makeLinesIter(s *State, fileVal Value, fmts []Value, autoClose bool) ([]Value, error) {
	// Match Lua 5.5 liolib.c:aux_lines upvalue layout:
	//   1) file handle
	//   2) number of format arguments
	//   3) boolean indicating whether to close on EOF
	//   4..3+n) format arguments
	var upBuf [8]Value
	var upvals []Value
	if 3+len(fmts) <= len(upBuf) {
		upvals = upBuf[:3+len(fmts)]
	} else {
		upvals = make([]Value, 3+len(fmts))
	}
	upvals[0] = fileVal
	upvals[1] = IntValue(int64(len(fmts)))
	upvals[2] = BoolValue(autoClose)
	copy(upvals[3:], fmts)
	iterVal, err := s.allocArenaNativeWithUpvals(&linesIterDesc, upvals)
	if err != nil {
		return nil, err
	}
	if autoClose {
		return []Value{iterVal, NilValue(), NilValue(), fileVal}, nil
	}
	return []Value{iterVal}, nil
}

func nativeFileLines(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'lines' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok || lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if len(args)-1 > 250 {
		return nil, fmt.Errorf("too many arguments")
	}
	return makeLinesIter(s, args[0], args[1:], false)
}

func nativeIOLines(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		inVal := s.defaultInputVal()
		if lf, ok := s.asLuaFile(inVal); !ok || lf.closed {
			return nil, fmt.Errorf("default input file is closed")
		}
		var fmts []Value
		if len(args) > 1 {
			fmts = args[1:]
		}
		if len(fmts) > 250 {
			return nil, fmt.Errorf("too many arguments")
		}
		return makeLinesIter(s, inVal, fmts, false)
	}
	fname, ok := s.stringArgView(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'lines' (string expected, got %s)", s.objTypeName(args[0]))
	}
	if len(args)-1 > 250 {
		return nil, fmt.Errorf("too many arguments")
	}
	tx, err := s.beginFileUDTx(false, false, int64(len(fname)), args[:1])
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	fname, _ = s.stringArgView(args[0])
	lf, err := openFileWithMode(fname, "r")
	if err != nil {
		return nil, fmt.Errorf("cannot open file '%s' (%v)", fname, err)
	}
	ud, err := s.allocFileUDRetry(&tx, lf, args[:1])
	if err != nil {
		closeUnregisteredFile(lf)
		return nil, err
	}
	tx.Release(&s.mem)
	res, err := makeLinesIter(s, ud, args[1:], true)
	if err != nil {
		_ = s.closeFileUD(ud, lf)
		return nil, err
	}
	return res, nil
}

// --- os library ---

func (s *State) initOSLib() *Table {
	osTbl, err := s.NewTable(0, 12)
	if err != nil {
		s.memExceeded = true
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(osTbl)); err != nil {
		s.memExceeded = true
		return nil
	}
	s.registerStaticFuncs(osTbl, stdOSFuncs[:])
	if s.memExceeded {
		return nil
	}
	return osTbl
}

func nativeOSTime(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{IntValue(time.Now().Unix())}, nil
	}
	if !args[0].IsTable() {
		return nil, fmt.Errorf("bad argument #1 to 'os.time' (table expected)")
	}
	tblVal := args[0]
	t := s.asTable(tblVal)
	readField := func(name string) (Value, error) {
		k, err := s.Intern(name)
		if err != nil {
			return NilValue(), err
		}
		v := t.RawGetStr(s, k)
		if v.IsNil() && t.hasMeta() {
			return s.finishGet(tblVal, StringValue(k))
		}
		return v, nil
	}
	getField := func(name string, def int, req bool, delta int64) (int, error) {
		v, err := readField(name)
		if err != nil {
			return 0, err
		}
		if v.IsNil() {
			if req {
				return 0, fmt.Errorf("field '%s' missing in date table", name)
			}
			return def, nil
		}
		iv, ok := s.CoerceInt(v)
		if !ok {
			return 0, fmt.Errorf("field '%s' is not an integer", name)
		}
		if iv < int64(math.MinInt32)+delta || iv > int64(math.MaxInt32)+delta {
			return 0, fmt.Errorf("field '%s' is out-of-bound", name)
		}
		return int(iv), nil
	}
	year, err := getField("year", 0, true, 1900)
	if err != nil {
		return nil, err
	}
	month, err := getField("month", 0, true, 1)
	if err != nil {
		return nil, err
	}
	day, err := getField("day", 0, true, 0)
	if err != nil {
		return nil, err
	}
	hour, err := getField("hour", 12, false, 0)
	if err != nil {
		return nil, err
	}
	min, err := getField("min", 0, false, 0)
	if err != nil {
		return nil, err
	}
	sec, err := getField("sec", 0, false, 0)
	if err != nil {
		return nil, err
	}
	isdstVal, err := readField("isdst")
	if err != nil {
		return nil, err
	}
	tm := resolveLocalDateTime(year, month, day, hour, min, sec, !isdstVal.IsNil(), !isdstVal.IsFalsy())
	// Normalize fields back into table per Lua 5.5 loslib.c:setallfields (honoring __newindex).
	normFields := [9]struct {
		name string
		val  Value
	}{
		{"year", IntValue(int64(tm.Year()))},
		{"month", IntValue(int64(tm.Month()))},
		{"day", IntValue(int64(tm.Day()))},
		{"hour", IntValue(int64(tm.Hour()))},
		{"min", IntValue(int64(tm.Minute()))},
		{"sec", IntValue(int64(tm.Second()))},
		{"yday", IntValue(int64(tm.YearDay()))},
		{"wday", IntValue(int64(tm.Weekday()) + 1)},
		{"isdst", BoolValue(tm.IsDST())},
	}
	for _, nf := range normFields {
		str15, err := s.Intern(nf.name)
		if err != nil {
			return nil, err
		}
		if err := s.tableSetStr(tblVal, str15, nf.val); err != nil {
			return nil, err
		}
	}
	return []Value{IntValue(tm.Unix())}, nil
}

// resolveLocalDateTime mirrors POSIX mktime's tm_isdst handling in pure Go:
// when hasDST is false (isdst == nil), time.Date auto-detects; when hasDST is true,
// the wall-clock fields are interpreted using the nearest local zone offset whose
// DST status matches wantDST (disambiguating autumn folds and normalizing mismatches).
func resolveLocalDateTime(year, month, day, hour, min, sec int, hasDST, wantDST bool) time.Time {
	base := time.Date(year, time.Month(month), day, hour, min, sec, 0, time.Local)
	if !hasDST {
		return base
	}
	off, ok := findLocalOffsetForDST(base, wantDST)
	if !ok {
		return base
	}
	wallUTC := time.Date(year, time.Month(month), day, hour, min, sec, 0, time.UTC)
	return time.Unix(wallUTC.Unix()-int64(off), 0).In(time.Local)
}

func findLocalOffsetForDST(base time.Time, wantDST bool) (int, bool) {
	if base.IsDST() == wantDST {
		_, off := base.Zone()
		return off, true
	}
	start, end := base.ZoneBounds()
	var fwdOff, bwdOff int
	var fwdDist, bwdDist time.Duration
	fwdOK, bwdOK := false, false

	cur := end
	for range 2 {
		if cur.IsZero() {
			break
		}
		probe := cur.In(time.Local)
		if probe.IsDST() == wantDST {
			_, fwdOff = probe.Zone()
			fwdDist = probe.Sub(base)
			if fwdDist < 0 {
				fwdDist = -fwdDist
			}
			fwdOK = true
			break
		}
		_, cur = probe.ZoneBounds()
	}

	cur = start
	for range 2 {
		if cur.IsZero() {
			break
		}
		probe := cur.Add(-time.Second).In(time.Local)
		if probe.IsDST() == wantDST {
			_, bwdOff = probe.Zone()
			bwdDist = base.Sub(probe)
			if bwdDist < 0 {
				bwdDist = -bwdDist
			}
			bwdOK = true
			break
		}
		cur, _ = probe.ZoneBounds()
	}

	if fwdOK && bwdOK {
		if fwdDist <= bwdDist {
			return fwdOff, true
		}
		return bwdOff, true
	}
	if fwdOK {
		return fwdOff, true
	}
	if bwdOK {
		return bwdOff, true
	}
	return 0, false
}

func checkTimeArg(s *State, args []Value, idx int, fnName string) (int64, error) {
	if idx >= len(args) {
		return 0, fmt.Errorf("bad argument #%d to '%s' (number expected, got no value)", idx+1, fnName)
	}
	a := args[idx]
	number := s.coerceNumber(a)
	i, ok := number.ToInt()
	if ok {
		return i, nil
	}
	if number.IsFloat() {
		return 0, fmt.Errorf("bad argument #%d to '%s' (number has no integer representation)", idx+1, fnName)
	}
	return 0, fmt.Errorf("bad argument #%d to '%s' (number expected, got %s)", idx+1, fnName, s.objTypeName(a))
}

func nativeOSDiffTime(s *State, args []Value) ([]Value, error) {
	t1, err := checkTimeArg(s, args, 0, "os.difftime")
	if err != nil {
		return nil, err
	}
	t2, err := checkTimeArg(s, args, 1, "os.difftime")
	if err != nil {
		return nil, err
	}
	var diff float64
	if t1 >= t2 {
		diff = float64(uint64(t1) - uint64(t2))
	} else {
		diff = -float64(uint64(t2) - uint64(t1))
	}
	return []Value{FloatValue(diff)}, nil
}

func nativeOSDate(s *State, args []Value) ([]Value, error) {
	fmtStr := "%c"
	if len(args) >= 1 && !args[0].IsNil() {
		if !args[0].IsString() && !args[0].IsNumber() {
			return nil, fmt.Errorf("bad argument #1 to 'date' (string expected, got %s)", s.objTypeName(args[0]))
		}
		fmtStr = s.FormatValue(args[0])
	}
	tm := time.Now()
	if len(args) >= 2 && !args[1].IsNil() {
		number := s.coerceNumber(args[1])
		sec, ok := number.ToInt()
		if !ok {
			if number.IsFloat() {
				return nil, fmt.Errorf("bad argument #2 to 'date' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #2 to 'date' (number expected, got %s)", s.objTypeName(args[1]))
		}
		// Match POSIX struct tm.tm_year (int32) representable range in loslib.c:os_date.
		const (
			minRepresentableUnix = -67768040609740800
			maxRepresentableUnix = 67768036191676799
		)
		if sec < minRepresentableUnix || sec > maxRepresentableUnix {
			return nil, fmt.Errorf("date result cannot be represented in this installation")
		}
		tm = time.Unix(sec, 0)
		if y := int64(tm.Year()) - 1900; y < math.MinInt32 || y > math.MaxInt32 {
			return nil, fmt.Errorf("date result cannot be represented in this installation")
		}
	}
	if strings.HasPrefix(fmtStr, "!") {
		tm = tm.UTC()
		fmtStr = fmtStr[1:]
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if fmtStr == "*t" {
		tbl, err := s.NewTable(0, 10)
		if err != nil {
			return nil, err
		}
		if err := s.PinTemp(TableValue(tbl)); err != nil {
			return nil, err
		}
		str16, err := s.Intern("year")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str16, IntValue(int64(tm.Year())))
		str17, err := s.Intern("month")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str17, IntValue(int64(tm.Month())))
		str18, err := s.Intern("day")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str18, IntValue(int64(tm.Day())))
		str19, err := s.Intern("hour")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str19, IntValue(int64(tm.Hour())))
		str20, err := s.Intern("min")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str20, IntValue(int64(tm.Minute())))
		str21, err := s.Intern("sec")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str21, IntValue(int64(tm.Second())))
		str22, err := s.Intern("wday")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str22, IntValue(int64(tm.Weekday())+1))
		str23, err := s.Intern("yday")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str23, IntValue(int64(tm.YearDay())))
		str24, err := s.Intern("isdst")
		if err != nil {
			return nil, err
		}
		tbl.RawSetStr(s, str24, BoolValue(tm.IsDST()))
		if err := s.ConsumeMemErr(); err != nil {
			return nil, err
		}
		return []Value{TableValue(tbl)}, nil
	}
	var sb strings.Builder
	checkGrow := func(add int) error {
		if s.memLimit > 0 {
			nextLen := sb.Len() + add
			need := int64(nextLen) + 48
			if sb.Cap() < nextLen {
				if doubled := sb.Cap() * 2; doubled > nextLen {
					need = int64(doubled) + 48
				}
			}
			if err := s.checkMem(need); err != nil {
				return err
			}
		}
		return nil
	}
	writeByte := func(b byte) error {
		if err := checkGrow(1); err != nil {
			return err
		}
		sb.WriteByte(b)
		return nil
	}
	writeStr := func(chunk string) error {
		if err := checkGrow(len(chunk)); err != nil {
			return err
		}
		sb.WriteString(chunk)
		return nil
	}
	for i := 0; i < len(fmtStr); i++ {
		if fmtStr[i] != '%' {
			if err := writeByte(fmtStr[i]); err != nil {
				return nil, err
			}
			continue
		}
		i++
		if i >= len(fmtStr) {
			return nil, fmt.Errorf("bad argument #1 to 'date' (invalid conversion specifier '%%')")
		}
		spec := fmtStr[i]
		// Support POSIX/C99 two-character %E / %O modifiers (loslib.c:LUA_STRFTIMEOPTIONS).
		if spec == 'E' || spec == 'O' {
			if i+1 >= len(fmtStr) {
				return nil, fmt.Errorf("bad argument #1 to 'date' (invalid conversion specifier '%%%c')", spec)
			}
			next := fmtStr[i+1]
			validMod := false
			if spec == 'E' {
				switch next {
				case 'c', 'C', 'x', 'X', 'y', 'Y':
					validMod = true
				}
			} else {
				switch next {
				case 'd', 'e', 'H', 'I', 'm', 'M', 'S', 'u', 'U', 'V', 'w', 'W', 'y':
					validMod = true
				}
			}
			if !validMod {
				return nil, fmt.Errorf("bad argument #1 to 'date' (invalid conversion specifier '%%%c%c')", spec, next)
			}
			i++
			spec = next
		}
		var err error
		switch spec {
		case '%':
			err = writeByte('%')
		case 'Y':
			err = writeStr(fmt.Sprintf("%04d", tm.Year()))
		case 'y':
			err = writeStr(fmt.Sprintf("%02d", tm.Year()%100))
		case 'C':
			err = writeStr(fmt.Sprintf("%02d", tm.Year()/100))
		case 'm':
			err = writeStr(fmt.Sprintf("%02d", tm.Month()))
		case 'd':
			err = writeStr(fmt.Sprintf("%02d", tm.Day()))
		case 'e':
			err = writeStr(fmt.Sprintf("%2d", tm.Day()))
		case 'H':
			err = writeStr(fmt.Sprintf("%02d", tm.Hour()))
		case 'I':
			h12 := tm.Hour() % 12
			if h12 == 0 {
				h12 = 12
			}
			err = writeStr(fmt.Sprintf("%02d", h12))
		case 'p':
			if tm.Hour() < 12 {
				err = writeStr("AM")
			} else {
				err = writeStr("PM")
			}
		case 'M':
			err = writeStr(fmt.Sprintf("%02d", tm.Minute()))
		case 'S':
			err = writeStr(fmt.Sprintf("%02d", tm.Second()))
		case 'a':
			err = writeStr(tm.Format("Mon"))
		case 'A':
			err = writeStr(tm.Format("Monday"))
		case 'b', 'h':
			err = writeStr(tm.Format("Jan"))
		case 'B':
			err = writeStr(tm.Format("January"))
		case 'c':
			err = writeStr(tm.Format("Mon Jan _2 15:04:05 2006"))
		case 'D', 'x':
			err = writeStr(tm.Format("01/02/06"))
		case 'F':
			err = writeStr(fmt.Sprintf("%04d-%02d-%02d", tm.Year(), tm.Month(), tm.Day()))
		case 'r':
			err = writeStr(tm.Format("03:04:05 PM"))
		case 'R':
			err = writeStr(fmt.Sprintf("%02d:%02d", tm.Hour(), tm.Minute()))
		case 'T', 'X':
			err = writeStr(tm.Format("15:04:05"))
		case 'j':
			err = writeStr(fmt.Sprintf("%03d", tm.YearDay()))
		case 'w':
			err = writeStr(fmt.Sprintf("%d", tm.Weekday()))
		case 'u':
			u := int(tm.Weekday())
			if u == 0 {
				u = 7
			}
			err = writeStr(fmt.Sprintf("%d", u))
		case 'U':
			err = writeStr(fmt.Sprintf("%02d", (tm.YearDay()-1+7-int(tm.Weekday()))/7))
		case 'W':
			monWday := (int(tm.Weekday()) + 6) % 7
			err = writeStr(fmt.Sprintf("%02d", (tm.YearDay()-1+7-monWday)/7))
		case 'g':
			isoY, _ := tm.ISOWeek()
			err = writeStr(fmt.Sprintf("%02d", isoY%100))
		case 'G':
			isoY, _ := tm.ISOWeek()
			err = writeStr(fmt.Sprintf("%04d", isoY))
		case 'V':
			_, isoW := tm.ISOWeek()
			err = writeStr(fmt.Sprintf("%02d", isoW))
		case 'n':
			err = writeByte('\n')
		case 't':
			err = writeByte('\t')
		case 'Z':
			zone, _ := tm.Zone()
			err = writeStr(zone)
		case 'z':
			err = writeStr(tm.Format("-0700"))
		default:
			return nil, fmt.Errorf("bad argument #1 to 'date' (invalid conversion specifier '%%%c')", fmtStr[i])
		}
		if err != nil {
			return nil, err
		}
	}
	ls, err := s.Intern(sb.String())
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeOSGetEnv(s *State, args []Value) ([]Value, error) {
	key, err := s.checkStringArg(args, 0, "getenv")
	if err != nil {
		return nil, err
	}
	v, ok := os.LookupEnv(key)
	if !ok {
		return []Value{NilValue()}, nil
	}
	ls, err := s.Intern(v)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeOSRemove(s *State, args []Value) ([]Value, error) {
	fname, err := s.checkStringArg(args, 0, "remove")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(fname); err != nil {
		return ioFail(s, err)
	}
	return []Value{TrueValue()}, nil
}

func nativeOSRename(s *State, args []Value) ([]Value, error) {
	oldName, err := s.checkStringArg(args, 0, "rename")
	if err != nil {
		return nil, err
	}
	newName, err := s.checkStringArg(args, 1, "rename")
	if err != nil {
		return nil, err
	}
	if err := os.Rename(oldName, newName); err != nil {
		return ioFail(s, err)
	}
	return []Value{TrueValue()}, nil
}

func nativeOSTmpName(s *State, _ []Value) ([]Value, error) {
	f, err := os.CreateTemp("", "moelua_name_*")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	// On POSIX systems, Lua 5.5's os.tmpname (mkstemp + close) keeps the created
	// file present to reserve the pathname until the caller removes it.
	if runtime.GOOS == "windows" {
		_ = os.Remove(name)
	}
	ls, err := s.Intern(name)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeOSSetLocale(s *State, args []Value) ([]Value, error) {
	hasLoc := len(args) >= 1 && !args[0].IsNil()
	var loc string
	if hasLoc {
		if !args[0].IsString() && !args[0].IsNumber() {
			return nil, fmt.Errorf("bad argument #1 to 'setlocale' (string expected, got %s)", s.objTypeName(args[0]))
		}
		loc = s.FormatValue(args[0])
	}
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #2 to 'setlocale' (string expected, got %s)", s.objTypeName(args[1]))
		}
		cat := s.FormatValue(args[1])
		switch cat {
		case "all", "collate", "ctype", "monetary", "numeric", "time":
		default:
			return nil, fmt.Errorf("bad argument #2 to 'setlocale' (invalid option '%s')", cat)
		}
	}
	if hasLoc {
		if loc == "C" || loc == "" || loc == "POSIX" {
			str25, err := s.Intern("C")
			if err != nil {
				return nil, err
			}
			return []Value{StringValue(str25)}, nil
		}
		return []Value{NilValue()}, nil
	}
	str26, err := s.Intern("C")
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(str26)}, nil
}

func nativeOSExecute(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{TrueValue()}, nil
	}
	if !args[0].IsString() && !args[0].IsNumber() {
		return nil, fmt.Errorf("bad argument #1 to 'os.execute' (string expected, got %s)", s.objTypeName(args[0]))
	}
	cmd := shellCommand(s.FormatValue(args[0]))
	s.inheritedStdStreams(cmd)
	s.childExecDepth.Add(1)
	defer s.childExecDepth.Add(-1)
	err := cmd.Run()
	return execResult(s, err)
}

func nativeOSExit(s *State, args []Value) ([]Value, error) {
	code := 0
	if len(args) >= 1 && !args[0].IsNil() {
		a := args[0]
		if a.IsBool() {
			if a.IsFalse() {
				code = 1
			}
		} else {
			number := s.coerceNumber(a)
			i, ok := number.ToInt()
			if ok {
				code = int(i)
			} else if number.IsFloat() {
				return nil, fmt.Errorf("bad argument #1 to 'os.exit' (number has no integer representation)")
			} else {
				return nil, fmt.Errorf("bad argument #1 to 'os.exit' (number expected, got %s)", s.objTypeName(a))
			}
		}
	}
	s.flushOpenFiles()
	if len(args) >= 2 && !args[1].IsFalsy() {
		s.Close()
	}
	os.Exit(code)
	return nil, nil
}

// --- package library & require ---

func (s *State) pkgField(name string) (Value, error) {
	pkg := s.pkgTbl()
	key, err := s.Intern(name)
	if err != nil {
		return NilValue(), err
	}
	v := pkg.RawGetStr(s, key)
	if v.IsNil() && pkg.hasMeta() {
		return s.finishGet(TableValue(pkg), StringValue(key))
	}
	return v, nil
}

func (s *State) registryField(name string) (Value, error) {
	reg := s.registry()
	key, err := s.Intern(name)
	if err != nil {
		return NilValue(), err
	}
	v := reg.RawGetStr(s, key)
	if v.IsNil() && reg.hasMeta() {
		return s.finishGet(TableValue(reg), StringValue(key))
	}
	return v, nil
}

func (s *State) tableGetStrAny(obj Value, key *LuaString) (Value, error) {
	if obj.IsTable() {
		t := s.asTable(obj)
		v := t.RawGetStr(s, key)
		if !v.IsNil() || !t.hasMeta() {
			return v, nil
		}
	}
	return s.finishGet(obj, StringValue(key))
}

func nativeSearcherPreload(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_preload' (string expected)")
	}
	var (
		name string
		key  *LuaString
		err  error
	)
	if args[0].IsString() {
		key = s.asString(args[0])
		name = s.strOf(key)
	} else {
		name = s.FormatValue(args[0])
		key, err = s.Intern(name)
		if err != nil {
			return nil, err
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(StringValue(key)); err != nil {
		return nil, err
	}
	preloadVal, err := s.registryField("_PRELOAD")
	if err != nil {
		return nil, err
	}
	v, err := s.tableGetStrAny(preloadVal, key)
	if err != nil {
		return nil, err
	}
	if v.IsNil() {
		msg, jerr := s.joinStrings("no field package.preload['", name, "']")
		if jerr != nil {
			return nil, jerr
		}
		ls, err := s.Intern(msg)
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	if err := s.PinTemp(v); err != nil {
		return nil, err
	}
	str27, err := s.Intern(":preload:")
	if err != nil {
		return nil, err
	}
	return []Value{v, StringValue(str27)}, nil
}

func nativeSearcherLua(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_lua' (string expected)")
	}
	name := s.FormatValue(args[0])
	pathVal, err := s.pkgField("path")
	if err != nil {
		return nil, err
	}
	if !pathVal.IsString() && !pathVal.IsNumber() {
		return nil, fmt.Errorf("'package.path' must be a string")
	}
	fname, errmsg, err := s.searchPath(name, s.FormatValue(pathVal), ".", string(filepath.Separator))
	if err != nil {
		return nil, err
	}
	if fname == "" {
		ls, ierr := s.Intern(errmsg)
		if ierr != nil {
			return nil, ierr
		}
		return []Value{StringValue(ls)}, nil
	}
	fnameLS, ierr := s.Intern(fname)
	if ierr != nil {
		return nil, ierr
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(StringValue(fnameLS)); err != nil {
		return nil, err
	}
	fn, errVal, err := s.loadFileChunk(fname, true, "bt")
	if err != nil {
		return nil, err
	}
	if fn.IsNil() {
		msg, jerr := s.joinStrings("error loading module '", name, "' from file '", fname, "':\n\t", s.FormatValue(errVal))
		if jerr != nil {
			return nil, jerr
		}
		return nil, errors.New(msg)
	}
	return []Value{fn, StringValue(fnameLS)}, nil
}

func nativeSearcherC(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_C' (string expected)")
	}
	name := s.FormatValue(args[0])
	cpathVal, err := s.pkgField("cpath")
	if err != nil {
		return nil, err
	}
	if !cpathVal.IsString() && !cpathVal.IsNumber() {
		return nil, fmt.Errorf("'package.cpath' must be a string")
	}
	fname, errmsg, err := s.searchPath(name, s.FormatValue(cpathVal), ".", string(filepath.Separator))
	if err != nil {
		return nil, err
	}
	if fname != "" {
		msg, jerr := s.joinStrings("error loading module '", name, "' from file '", fname, "':\n\tdynamic libraries not enabled; check your Lua installation")
		if jerr != nil {
			return nil, jerr
		}
		return nil, errors.New(msg)
	}
	ls, ierr := s.Intern(errmsg)
	if ierr != nil {
		return nil, ierr
	}
	return []Value{StringValue(ls)}, nil
}

func nativeSearcherCroot(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_Croot' (string expected)")
	}
	name := s.FormatValue(args[0])
	dot := strings.IndexByte(name, '.')
	if dot < 0 {
		return nil, nil // root module: nothing to do (matching loadlib.c:searcher_Croot)
	}
	root := name[:dot]
	cpathVal, err := s.pkgField("cpath")
	if err != nil {
		return nil, err
	}
	if !cpathVal.IsString() && !cpathVal.IsNumber() {
		return nil, fmt.Errorf("'package.cpath' must be a string")
	}
	fname, errmsg, err := s.searchPath(root, s.FormatValue(cpathVal), ".", string(filepath.Separator))
	if err != nil {
		return nil, err
	}
	if fname != "" {
		msg, jerr := s.joinStrings("error loading module '", name, "' from file '", fname, "':\n\tdynamic libraries not enabled; check your Lua installation")
		if jerr != nil {
			return nil, jerr
		}
		return nil, errors.New(msg)
	}
	ls, ierr := s.Intern(errmsg)
	if ierr != nil {
		return nil, ierr
	}
	return []Value{StringValue(ls)}, nil
}

func nativeRequire(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || (!args[0].IsString() && !args[0].IsNumber()) {
		return nil, fmt.Errorf("bad argument #1 to 'require' (string expected)")
	}
	var (
		name string
		key  *LuaString
		err  error
	)
	if args[0].IsString() {
		key = s.asString(args[0])
		name = s.strOf(key)
	} else {
		name = s.FormatValue(args[0])
		key, err = s.Intern(name)
		if err != nil {
			return nil, err
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(StringValue(key)); err != nil {
		return nil, err
	}
	loadedVal, err := s.registryField("_LOADED")
	if err != nil {
		return nil, err
	}
	// Root _LOADED (and later searchers / loader / extra / result) on the active thread
	// stack across all Lua callbacks so GC cannot prematurely finalize them while require runs.
	th := s.cur()
	savedTop := th.top
	baseTop := s.luaFrameTop(th)
	if err := s.ensureStackWithRoots(th, baseTop+5, loadedVal, nil); err != nil {
		return nil, err
	}
	stSlice := th.stackSlice(s.arena)
	stSlice[baseTop] = loadedVal
	stSlice[baseTop+1] = NilValue()
	stSlice[baseTop+2] = NilValue()
	th.top = baseTop + 3
	okRet := false
	defer func() {
		if okRet {
			stSlice := th.stackSlice(s.arena)
			stSlice[baseTop] = NilValue()
			stSlice[baseTop+1] = NilValue()
			stSlice[baseTop+2] = NilValue()
			th.top = savedTop
		}
	}()
	existing, err := s.tableGetStrAny(loadedVal, key)
	if err != nil {
		return nil, err
	}
	if !existing.IsFalsy() {
		okRet = true
		return []Value{existing}, nil
	}
	sv, err := s.pkgField("searchers")
	if err != nil {
		return nil, err
	}
	if !sv.IsTable() {
		return nil, fmt.Errorf("'package.searchers' must be a table")
	}
	st := s.asTable(sv)
	th.stackSlice(s.arena)[baseTop+1] = sv
	var errs strings.Builder
	hasErrPrefix := false
	ensureErrPrefix := func() error {
		if hasErrPrefix {
			return nil
		}
		if s.memLimit > 0 {
			if merr := s.checkMem(int64(len(name)) + 64); merr != nil {
				return merr
			}
		}
		errs.WriteString("module '")
		errs.WriteString(name)
		errs.WriteString("' not found:")
		hasErrPrefix = true
		return nil
	}
	var loader, extra Value
	for i := int64(1); ; i++ {
		searcher := st.RawGetInt(s, i)
		if searcher.IsNil() {
			if cerr := ensureErrPrefix(); cerr != nil {
				return nil, cerr
			}
			return nil, errors.New(errs.String())
		}
		res, err := s.callUnprotected(searcher, StringValue(key))
		if err != nil {
			return nil, err
		}
		if len(res) > 0 && res[0].IsFunction() {
			loader = res[0]
			if len(res) > 1 {
				extra = res[1]
			} else {
				extra = NilValue()
			}
			break
		}
		if len(res) > 0 && (res[0].IsString() || res[0].IsNumber()) {
			th.stackSlice(s.arena)[baseTop+2] = res[0]
			if cerr := ensureErrPrefix(); cerr != nil {
				return nil, cerr
			}
			smsg := s.FormatValue(res[0])
			if s.memLimit > 0 {
				if merr := s.checkMem(int64(errs.Len()) + int64(len(smsg)) + 64); merr != nil {
					return nil, merr
				}
			}
			errs.WriteString("\n\t")
			errs.WriteString(smsg)
		}
	}
	stSlice = th.stackSlice(s.arena)
	stSlice[baseTop+1] = loader
	stSlice[baseTop+2] = extra
	res, err := s.callUnprotected(loader, StringValue(key), extra)
	if err != nil {
		return nil, err
	}
	if len(res) > 0 && !res[0].IsNil() {
		th.stackSlice(s.arena)[baseTop+1] = res[0]
		if err := s.tableSetStr(loadedVal, key, res[0]); err != nil {
			return nil, err
		}
	}
	finalVal, err := s.tableGetStrAny(loadedVal, key)
	if err != nil {
		return nil, err
	}
	if finalVal.IsNil() {
		finalVal = TrueValue()
		if err := s.tableSetStr(loadedVal, key, finalVal); err != nil {
			return nil, err
		}
	}
	okRet = true
	return []Value{finalVal, extra}, nil
}

func (s *State) checkedReplaceSize(src, oldStr, newStr string) (int64, error) {
	baseLen := int64(len(src))
	if oldStr == "" {
		return baseLen, nil
	}
	cnt := int64(strings.Count(src, oldStr))
	if cnt == 0 {
		return baseLen, nil
	}
	diff := int64(len(newStr)) - int64(len(oldStr))
	if diff > 0 && cnt > (math.MaxInt64-baseLen)/diff {
		return 0, s.memError()
	}
	outLen := baseLen + cnt*diff
	if s.memLimit > 0 {
		if err := s.checkMem(outLen + 48); err != nil {
			return 0, err
		}
	}
	return outLen, nil
}

// forEachSearchCandidate streams ';' -delimited candidates after replacing '?' with name
// (matching PUC-Rio loadlib.c:488-495: '?' expansion happens BEFORE ';' splitting), while
// enforcing memLimit without materializing quadratic expansions.
func (s *State) forEachSearchCandidate(path, name string, fn func(cand string) (bool, error)) error {
	hasSemi := strings.IndexByte(name, ';') >= 0
	if !hasSemi {
		for tmpl := range strings.SplitSeq(path, ";") {
			if _, err := s.checkedReplaceSize(tmpl, "?", name); err != nil {
				return err
			}
			cand := strings.ReplaceAll(tmpl, "?", name)
			stop, err := fn(cand)
			if err != nil || stop {
				return err
			}
		}
		return nil
	}
	var cur strings.Builder
	var stopped bool
	emitPiece := func(piece string) error {
		for len(piece) > 0 {
			semi := strings.IndexByte(piece, ';')
			if semi < 0 {
				if s.memLimit > 0 {
					if err := s.checkMem(int64(cur.Len()) + int64(len(piece)) + 48); err != nil {
						return err
					}
				}
				cur.WriteString(piece)
				return nil
			}
			if semi > 0 {
				if s.memLimit > 0 {
					if err := s.checkMem(int64(cur.Len()) + int64(semi) + 48); err != nil {
						return err
					}
				}
				cur.WriteString(piece[:semi])
			}
			cand := cur.String()
			cur.Reset()
			stop, err := fn(cand)
			if err != nil {
				return err
			}
			if stop {
				stopped = true
				return nil
			}
			piece = piece[semi+1:]
		}
		return nil
	}
	rest := path
	for !stopped {
		q := strings.IndexByte(rest, '?')
		if q < 0 {
			if err := emitPiece(rest); err != nil {
				return err
			}
			break
		}
		if err := emitPiece(rest[:q]); err != nil {
			return err
		}
		if stopped {
			break
		}
		if err := emitPiece(name); err != nil {
			return err
		}
		rest = rest[q+1:]
	}
	if !stopped {
		_, err := fn(cur.String())
		return err
	}
	return nil
}

func (s *State) searchPath(name, path, sep, rep string) (string, string, error) {
	if sep != "" {
		if _, err := s.checkedReplaceSize(name, sep, rep); err != nil {
			return "", "", err
		}
		name = strings.ReplaceAll(name, sep, rep)
	}
	var errBuf strings.Builder
	var found string
	idx := 0
	err := s.forEachSearchCandidate(path, name, func(cand string) (bool, error) {
		if cand != "" {
			if f, oerr := os.Open(cand); oerr == nil {
				_ = f.Close()
				found = cand
				return true, nil
			}
		}
		// Exact Lua 5.5 loadlib.c:pusherrornotfound formatting
		addLen := int64(len(cand)) + 11
		if idx == 0 {
			addLen = int64(len(cand)) + 10
		}
		if s.memLimit > 0 {
			if merr := s.checkMem(int64(errBuf.Len()) + addLen + 48); merr != nil {
				return false, merr
			}
		}
		if idx == 0 {
			errBuf.WriteString("no file '")
		} else {
			errBuf.WriteString("'\n\tno file '")
		}
		errBuf.WriteString(cand)
		idx++
		return false, nil
	})
	if err != nil {
		return "", "", err
	}
	if found != "" {
		return found, "", nil
	}
	if s.memLimit > 0 {
		if err := s.checkMem(int64(errBuf.Len()) + 49); err != nil {
			return "", "", err
		}
	}
	errBuf.WriteByte('\'')
	return "", errBuf.String(), nil
}

func nativePackageSearchPath(s *State, args []Value) ([]Value, error) {
	name, err := s.checkStringArg(args, 0, "searchpath")
	if err != nil {
		return nil, err
	}
	path, err := s.checkStringArg(args, 1, "searchpath")
	if err != nil {
		return nil, err
	}
	sep := "."
	if len(args) >= 3 && !args[2].IsNil() {
		if !args[2].IsString() && !args[2].IsNumber() {
			return nil, fmt.Errorf("bad argument #3 to 'searchpath' (string expected, got %s)", s.objTypeName(args[2]))
		}
		sep = s.FormatValue(args[2])
	}
	rep := string(filepath.Separator)
	if len(args) >= 4 && !args[3].IsNil() {
		if !args[3].IsString() && !args[3].IsNumber() {
			return nil, fmt.Errorf("bad argument #4 to 'searchpath' (string expected, got %s)", s.objTypeName(args[3]))
		}
		rep = s.FormatValue(args[3])
	}
	fname, errmsg, err := s.searchPath(name, path, sep, rep)
	if err != nil {
		return nil, err
	}
	if fname == "" {
		ls, ierr := s.Intern(errmsg)
		if ierr != nil {
			return nil, ierr
		}
		return []Value{NilValue(), StringValue(ls)}, nil
	}
	ls, ierr := s.Intern(fname)
	if ierr != nil {
		return nil, ierr
	}
	return []Value{StringValue(ls)}, nil
}

func nativePackageLoadLib(s *State, args []Value) ([]Value, error) {
	if _, err := s.checkStringArg(args, 0, "loadlib"); err != nil {
		return nil, err
	}
	if _, err := s.checkStringArg(args, 1, "loadlib"); err != nil {
		return nil, err
	}
	str28, err := s.Intern("dynamic libraries not enabled; check your Lua installation")
	if err != nil {
		return nil, err
	}
	pinned := s.allocCanFail()
	var mark int
	if pinned {
		mark = s.PinTempMark()
		if err := s.PinTemp(StringValue(str28)); err != nil {
			s.UnpinTemp(mark)
			return nil, err
		}
	}
	str29, err := s.Intern("absent")
	if pinned {
		s.UnpinTemp(mark)
	}
	if err != nil {
		return nil, err
	}
	return []Value{
		NilValue(),
		StringValue(str28),
		StringValue(str29),
	}, nil
}

func (s *State) packageSearchersTable() (*Table, error) {
	pkg := s.pkgTbl()
	if pkg == nil {
		return nil, fmt.Errorf("moelua: package library is not opened")
	}
	key, ok := s.LookupString("searchers")
	if !ok {
		return nil, fmt.Errorf("moelua: package.searchers must be a table")
	}
	sv := pkg.RawGetStr(s, key)
	if !sv.IsTable() {
		return nil, fmt.Errorf("moelua: package.searchers must be a table")
	}
	return s.asTable(sv), nil
}

// AddFS registers a Lua package.searchers loader backed by fsys (e.g. embed.FS or os.DirFS).
// Multiple AddFS calls are searched in registration order, right after package.preload and before
// OS filesystem searchers. Module paths honor package.path templates (with leading "./" stripped)
// and reject invalid io/fs paths (such as ".." traversal or absolute paths).
func (s *State) AddFS(fsys fs.FS) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if fsys == nil {
		return fmt.Errorf("moelua: AddFS requires a non-nil fs.FS")
	}
	st, err := s.packageSearchersTable()
	if err != nil {
		return err
	}
	searcher, err := s.NewNative(&NativeFunc{
		Name:        "searcher_fs",
		Collectable: true,
		Fn: func(s *State, args []Value) ([]Value, error) {
			return searchFSModule(s, fsys, args)
		},
	})
	if err != nil {
		return err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(searcher); err != nil {
		return err
	}
	n := st.Len(s)
	pos := min(int64(2+s.fsSearchers), n+1)
	if pos < 1 {
		pos = 1
	}
	rollback := func(from int64) {
		for j := from; j < n; j++ {
			st.RawSetInt(s, j+1, st.RawGetInt(s, j+2))
			_ = s.ConsumeMemErr()
		}
		st.RawSetInt(s, n+1, NilValue())
		_ = s.ConsumeMemErr()
	}
	// Grow slot n+1 first; if allocation fails under memLimit, abort before overwriting any
	// existing searcher slot and roll back any shifted slots cleanly.
	if pos <= n {
		st.RawSetInt(s, n+1, st.RawGetInt(s, n))
		if err := s.ConsumeMemErr(); err != nil {
			return err
		}
		for i := n - 1; i >= pos; i-- {
			st.RawSetInt(s, i+1, st.RawGetInt(s, i))
			if err := s.ConsumeMemErr(); err != nil {
				rollback(i + 1)
				return err
			}
		}
	}
	st.RawSetInt(s, pos, searcher)
	if err := s.ConsumeMemErr(); err != nil {
		if pos <= n {
			rollback(pos)
		}
		return err
	}
	s.fsSearchers++
	return nil
}

// AddSearcher appends a custom module searcher function to package.searchers.
func (s *State) AddSearcher(fn *NativeFunc) error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if fn == nil {
		return fmt.Errorf("moelua: AddSearcher requires a non-nil searcher")
	}
	st, err := s.packageSearchersTable()
	if err != nil {
		return err
	}
	v, err := s.NewNative(fn)
	if err != nil {
		return err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(v); err != nil {
		return err
	}
	st.RawSetInt(s, st.Len(s)+1, v)
	return s.ConsumeMemErr()
}

func searchFSModule(s *State, fsys fs.FS, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_fs' (string expected)")
	}
	name := s.FormatValue(args[0])
	pathStr := defaultLuaPath
	if pkg := s.pkgTbl(); pkg != nil {
		str31, err := s.Intern("path")
		if err != nil {
			return nil, err
		}
		if pv := pkg.RawGetStr(s, str31); pv.IsString() {
			pathStr = s.strVal(pv)
		}
	}
	if _, err := s.checkedReplaceSize(name, ".", "/"); err != nil {
		return nil, err
	}
	rel := strings.ReplaceAll(name, ".", "/")
	var tried strings.Builder
	var triedCount int
	appendTried := func(prefix, cand, suffix string) error {
		add := int64(len(prefix)) + int64(len(cand)) + int64(len(suffix))
		if triedCount > 0 {
			add += 2
		}
		if s.memLimit > 0 {
			if err := s.checkMem(int64(tried.Len()) + add + 48); err != nil {
				return err
			}
		}
		if triedCount > 0 {
			tried.WriteString("\n\t")
		}
		tried.WriteString(prefix)
		tried.WriteString(cand)
		tried.WriteString(suffix)
		triedCount++
		return nil
	}
	var loadedRes []Value
	err := s.forEachSearchCandidate(pathStr, rel, func(rawCand string) (bool, error) {
		if rawCand == "" {
			return false, nil
		}
		cand := strings.ReplaceAll(rawCand, "\\", "/")
		for strings.HasPrefix(cand, "./") {
			cand = cand[2:]
		}
		if !fs.ValidPath(cand) {
			if err := appendTried("no file '", cand, "' (invalid fs path)"); err != nil {
				return false, err
			}
			return false, nil
		}
		f, err := fsys.Open(cand)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if err := appendTried("no file '", cand, "' (in fs.FS)"); err != nil {
					return false, err
				}
				return false, nil
			}
			msg, jerr := s.joinStrings("error reading module '", name, "' from file '", cand, "': ", err.Error())
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		if fi, serr := f.Stat(); serr == nil && fi.IsDir() {
			_ = f.Close()
			msg, jerr := s.joinStrings("error reading module '", name, "' from file '", cand, "': is a directory")
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		fn, err := s.LoadChunkReader(f, "@"+cand)
		_ = f.Close()
		if err != nil {
			if errors.Is(err, errCoroCloseSelf) {
				return false, err
			}
			var fre loadFileReadErr
			if errors.As(err, &fre) {
				msg, jerr := s.joinStrings("error reading module '", name, "' from file '", cand, "': ", fre.err.Error())
				if jerr != nil {
					return false, jerr
				}
				return false, errors.New(msg)
			}
			if isMemError(err) {
				return false, err
			}
			errMsg := err.Error()
			var le *LuaError
			if errors.As(err, &le) {
				errMsg = s.FormatValue(le.Val)
			}
			msg, jerr := s.joinStrings("error loading module '", name, "' from file '", cand, "':\n\t", errMsg)
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		mark := s.PinTempMark()
		if err := s.PinTemp(fn); err != nil {
			s.UnpinTemp(mark)
			return false, err
		}
		candStr, ierr := s.Intern(cand)
		s.UnpinTemp(mark)
		if ierr != nil {
			return false, ierr
		}
		loadedRes = []Value{fn, StringValue(candStr)}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if loadedRes != nil {
		return loadedRes, nil
	}
	if triedCount == 0 {
		str32, err := s.Intern("no file in fs.FS")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str32)}, nil
	}
	ls, ierr := s.Intern(tried.String())
	if ierr != nil {
		return nil, ierr
	}
	return []Value{StringValue(ls)}, nil
}
