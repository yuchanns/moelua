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
	if err == nil {
		err = ferr
	}
	if fi.cmd != nil {
		werr := fi.cmd.Wait()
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
	f          *os.File
	r          *bufio.Reader
	w          *bufio.Writer
	inner      *fileInner
	removePath string
	bufMode    uint8
	cmd        *exec.Cmd
	closed     bool
	isStd      bool
}

func (lf *luaFile) memBytes() int64 {
	if lf == nil || lf.closed {
		return 0
	}
	n := int64(64)
	if lf.w != nil {
		n += int64(lf.w.Size())
	}
	if lf.r != nil {
		n += int64(lf.r.Size())
	}
	return n
}

func (lf *luaFile) reader() *bufio.Reader {
	if lf.r == nil {
		lf.r = bufio.NewReader(lf.f)
	}
	return lf.r
}

func (s *State) ensureFileReader(lf *luaFile) (*bufio.Reader, error) {
	if lf.r != nil {
		return lf.r, nil
	}
	if s.memLimit > 0 {
		if err := s.checkMem(4096); err != nil {
			return nil, err
		}
	}
	r := bufio.NewReader(lf.f)
	lf.r = r
	sz := int64(r.Size())
	s.extraMemBytes += sz
	if s.collector != nil {
		s.collector.AddDebt(sz)
	}
	return r, nil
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
	var err error
	if lf.inner != nil {
		lf.inner.mu.Lock()
		lf.inner.w = lf.w
		lf.inner.mu.Unlock()
		err = lf.inner.flushAndClose()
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
	lf.w = nil
	lf.r = nil
	return err
}

func (s *State) emitWarning(msg string) {
	if !s.warnOn || s.errOut == nil {
		return
	}
	_, _ = fmt.Fprintf(s.errOut, "Lua warning: %s\n", msg)
}

func (s *State) emitWarningParts(parts ...string) error {
	if !s.warnOn || s.errOut == nil {
		return nil
	}
	cancelFn := s.nativeCancelFunc()
	work := 0
	_, _ = io.WriteString(s.errOut, "Lua warning: ")
	for _, p := range parts {
		if err := writeIOStringWithCancel(s.errOut, p, cancelFn, &work); err != nil {
			return err
		}
	}
	_, _ = io.WriteString(s.errOut, "\n")
	return nil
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
	cancelFn := s.nativeCancelFunc()
	if len(args) == 1 && args[0].IsString() {
		first := s.asString(args[0]).Str()
		if nul, cerr := indexByteWithCancel(first, 0, cancelFn); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			first = first[:nul]
		}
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
	// (matches Lua 5.5 lbaselib.c:luaB_warn & lauxlib.c:warnf C-string semantics).
	work := 0
	_, _ = io.WriteString(s.errOut, "Lua warning: ")
	for _, a := range args {
		var str string
		if a.IsString() {
			str = s.asString(a).Str()
		} else {
			str = s.FormatValue(a)
		}
		if nul, cerr := indexByteWithCancel(str, 0, cancelFn); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			str = str[:nul]
		}
		if err := writeIOStringWithCancel(s.errOut, str, cancelFn, &work); err != nil {
			return nil, err
		}
	}
	_, _ = io.WriteString(s.errOut, "\n")
	return nil, nil
}

type loadReaderLuaErr struct {
	val Value
	msg string
}

func (e loadReaderLuaErr) Error() string { return e.msg }

type loadFileReadErr struct {
	err error
}

func (e loadFileReadErr) Error() string { return e.err.Error() }

func (e loadFileReadErr) Unwrap() error { return e.err }

type fileErrReader struct {
	r io.Reader
}

func (f fileErrReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, loadFileReadErr{err: err}
	}
	return n, err
}

// luaFuncReader adapts a Lua reader function passed to load(reader, ...) into a lazy,
// ZIO-style io.Reader without draining the whole stream into memory before compiling/undumping.
type luaFuncReader struct {
	s   *State
	fn  Value
	cur string
	off int
	eof bool
}

func (r *luaFuncReader) Read(p []byte) (int, error) {
	if r.off < len(r.cur) {
		n := copy(p, r.cur[r.off:])
		r.off += n
		if r.off >= len(r.cur) {
			r.cur = ""
			r.off = 0
		}
		return n, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	res, err := r.s.Call(r.fn)
	if err != nil {
		r.eof = true
		if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
			return 0, err
		}
		ev := errorToLuaValue(r.s, err)
		return 0, loadReaderLuaErr{val: ev, msg: r.s.FormatValue(ev)}
	}
	if len(res) == 0 || res[0].IsNil() {
		r.eof = true
		return 0, io.EOF
	}
	if !res[0].IsString() && !res[0].IsNumber() {
		r.eof = true
		return 0, fmt.Errorf("reader function must return a string")
	}
	piece := r.s.FormatValue(res[0])
	if piece == "" {
		r.eof = true
		return 0, io.EOF
	}
	n := copy(p, piece)
	if n < len(piece) {
		r.cur = piece
		r.off = n
	}
	return n, nil
}

func (s *State) undumpBytes(data []byte) (*bytecode.Proto, error) {
	cancelFn := s.nativeCancelFunc()
	if s.memLimit > 0 || cancelFn != nil {
		var checkMem func(int64) error
		if s.memLimit > 0 {
			checkMem = func(n int64) error {
				return s.checkMem(n)
			}
		}
		return bytecode.UndumpWithControls(data, checkMem, cancelFn)
	}
	return bytecode.Undump(data)
}

func (s *State) setChunkEnv(cl *Closure, env Value) error {
	if cl.nUpvals == 0 {
		return nil
	}
	uv, err := s.allocClosedUpval(env)
	if err != nil {
		return s.memError()
	}
	cl.upvalsSlice(s.arena)[0] = uv.self
	if cl.hdr.IsBlack() {
		s.collector.Barrier(cl.self, uv.self)
	}
	return nil
}

// formatUndumpErr aligns binary chunk loader errors with PUC-Rio lundump.c:45-48,399-403:
// "%s: bad binary format (%s)" where name strips leading '@'/'=' (after NUL truncation)
// or uses "binary string" for 0x1b.
func formatUndumpErr(chunkName string, err error) error {
	if err == nil || isUncatchableErr(err) || isMemError(err) {
		return err
	}
	msg := err.Error()
	var why string
	switch {
	case strings.HasPrefix(msg, "undump: "):
		why = strings.TrimPrefix(msg, "undump: ")
	case strings.HasPrefix(msg, "verify: "):
		why = strings.TrimPrefix(msg, "verify: ")
	default:
		return err
	}
	name := chunkName
	if len(name) > 0 {
		if name[0] == 0x1b {
			name = "binary string"
		} else {
			if nul := strings.IndexByte(name, 0); nul >= 0 {
				name = name[:nul]
			}
			if len(name) > 0 && (name[0] == '@' || name[0] == '=') {
				name = name[1:]
			}
		}
	}
	return fmt.Errorf("%s: bad binary format (%s)", name, why)
}

func (s *State) loadChunkString(src, chunkName, mode string, env Value, hasEnv, stripFileHeader bool) (Value, error) {
	cancelFn := s.nativeCancelFunc()
	isBin := len(src) > 0 && src[0] == 0x1b
	if isBin {
		allowBin, cerr := containsByteWithCancel(mode, 'b', cancelFn)
		if cerr != nil {
			return NilValue(), cerr
		}
		if !allowBin {
			return NilValue(), fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode)
		}
		p, err := s.undumpBytes(unsafe.Slice(unsafe.StringData(src), len(src)))
		if err != nil {
			return NilValue(), formatUndumpErr(chunkName, err)
		}
		cl, err := s.Load(p)
		if err != nil {
			return NilValue(), err
		}
		if hasEnv {
			if err := s.setChunkEnv(cl, env); err != nil {
				return NilValue(), err
			}
		}
		return ClosureValue(cl), nil
	}
	allowText, cerr := containsByteWithCancel(mode, 't', cancelFn)
	if cerr != nil {
		return NilValue(), cerr
	}
	if !allowText {
		return NilValue(), fmt.Errorf("attempt to load a text chunk (mode is '%s')", mode)
	}
	if s.compilerFn == nil {
		return NilValue(), fmt.Errorf("text compiler not configured")
	}
	var p *bytecode.Proto
	var err error
	if s.compilerReaderFn != nil {
		// Default compiler: preserve string fast path while honoring memLimit, execution controls,
		// shared VM nesting budget (lparser.c:570), and exact Lua 5.5 file-header stripping policy.
		ccallOpt, ccallCleanup := s.compilerNestingOpt()
		defer ccallCleanup()
		opts := []compiler.Option{compiler.SkipFileHeader(stripFileHeader), ccallOpt}
		if s.memLimit > 0 {
			opts = append(opts, compiler.WithMemoryCheck(func(n int64) error {
				return s.checkMem(n)
			}))
		}
		if cancelFn != nil {
			opts = append(opts, compiler.WithCancel(cancelFn))
		}
		p, err = compiler.Compile(chunkName, src, opts...)
	} else {
		p, err = s.compilerFn(chunkName, src)
	}
	if err != nil {
		return NilValue(), err
	}
	cl, err := s.Load(p)
	if err != nil {
		return NilValue(), err
	}
	if hasEnv {
		if err := s.setChunkEnv(cl, env); err != nil {
			return NilValue(), err
		}
	}
	return ClosureValue(cl), nil
}

func (s *State) loadChunkBytes(data []byte, chunkName, mode string, env Value, hasEnv bool) (Value, error) {
	isBin := len(data) > 0 && data[0] == 0x1b
	if isBin {
		allowBin, cerr := containsByteWithCancel(mode, 'b', s.nativeCancelFunc())
		if cerr != nil {
			return NilValue(), cerr
		}
		if !allowBin {
			return NilValue(), fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode)
		}
		p, err := s.undumpBytes(data)
		if err != nil {
			return NilValue(), formatUndumpErr(chunkName, err)
		}
		cl, err := s.Load(p)
		if err != nil {
			return NilValue(), err
		}
		if hasEnv {
			if err := s.setChunkEnv(cl, env); err != nil {
				return NilValue(), err
			}
		}
		return ClosureValue(cl), nil
	}
	return s.loadChunkString(string(data), chunkName, mode, env, hasEnv, false)
}

func (s *State) loadChunkReader(r io.Reader, chunkName, mode string, env Value, hasEnv, stripFileHeader bool) (Value, error) {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, 4096)
	}
	if stripFileHeader {
		// Strip optional UTF-8 BOM (only peek 3 bytes if byte 0 == 0xEF).
		b0, err := br.Peek(1)
		if err != nil && !errors.Is(err, io.EOF) {
			return NilValue(), loadFileReadErr{err: err}
		}
		if len(b0) == 1 && b0[0] == 0xEF {
			b3, perr := br.Peek(3)
			if perr != nil && !errors.Is(perr, io.EOF) {
				return NilValue(), loadFileReadErr{err: perr}
			}
			if len(b3) == 3 && b3[0] == 0xEF && b3[1] == 0xBB && b3[2] == 0xBF {
				_, _ = br.Discard(3)
			}
		}
		// Strip optional initial '#' comment line (lauxlib.c:luaL_loadfilex).
		b0, err = br.Peek(1)
		if err != nil && !errors.Is(err, io.EOF) {
			return NilValue(), loadFileReadErr{err: err}
		}
		sawShebangNoNL := false
		if len(b0) == 1 && b0[0] == '#' {
			cancelFn := s.nativeCancelFunc()
			var skipped int64
			for {
				skipped++
				if cancelFn != nil && (skipped&4095) == 0 {
					if cerr := cancelFn(); cerr != nil {
						return NilValue(), cerr
					}
				}
				pb, perr := br.Peek(1)
				if perr != nil {
					if errors.Is(perr, io.EOF) {
						sawShebangNoNL = true
						break
					}
					return NilValue(), loadFileReadErr{err: perr}
				}
				if pb[0] == '\n' {
					b2, perr2 := br.Peek(2)
					if perr2 != nil && !errors.Is(perr2, io.EOF) {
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
						sawShebangNoNL = true
						break
					}
					return NilValue(), loadFileReadErr{err: rerr}
				}
			}
		}
		if sawShebangNoNL {
			// Match lauxlib.c:838-839: skipping a '#' comment line always injects a '\n'
			// for line-number accounting even when the file ends without a trailing newline.
			br = bufio.NewReaderSize(strings.NewReader("\n"), 16)
		}
	}

	b0, err := br.Peek(1)
	if err != nil && !errors.Is(err, io.EOF) {
		if stripFileHeader {
			return NilValue(), loadFileReadErr{err: err}
		}
		return NilValue(), err
	}
	isBin := len(b0) == 1 && b0[0] == 0x1b
	var streamTempBytes int64
	defer func() {
		s.tempBytes -= streamTempBytes
	}()
	var checkMem func(int64) error
	if s.memLimit > 0 {
		checkMem = func(n int64) error {
			if n <= streamTempBytes {
				return nil
			}
			delta := n - streamTempBytes
			if merr := s.checkMem(delta); merr != nil {
				return merr
			}
			streamTempBytes = n
			s.tempBytes += delta
			return nil
		}
	}
	cancelFn := s.nativeCancelFunc()
	if isBin {
		allowBin, cerr := containsByteWithCancel(mode, 'b', cancelFn)
		if cerr != nil {
			return NilValue(), cerr
		}
		if !allowBin {
			return NilValue(), fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode)
		}
		p, uerr := bytecode.UndumpReaderWithControls(br, checkMem, cancelFn)
		if uerr != nil {
			return NilValue(), formatUndumpErr(chunkName, uerr)
		}
		s.tempBytes -= streamTempBytes
		streamTempBytes = 0
		cl, lerr := s.Load(p)
		if lerr != nil {
			return NilValue(), lerr
		}
		if hasEnv {
			if err := s.setChunkEnv(cl, env); err != nil {
				return NilValue(), err
			}
		}
		return ClosureValue(cl), nil
	}
	allowText, cerr := containsByteWithCancel(mode, 't', cancelFn)
	if cerr != nil {
		return NilValue(), cerr
	}
	if !allowText {
		return NilValue(), fmt.Errorf("attempt to load a text chunk (mode is '%s')", mode)
	}
	if s.compilerFn == nil {
		return NilValue(), fmt.Errorf("text compiler not configured")
	}
	var p *bytecode.Proto
	if s.compilerReaderFn != nil {
		ccallOpt, ccallCleanup := s.compilerNestingOpt()
		defer ccallCleanup()
		opts := []compiler.Option{compiler.SkipFileHeader(false), ccallOpt}
		if checkMem != nil {
			opts = append(opts, compiler.WithMemoryCheck(checkMem))
		}
		if cancelFn != nil {
			opts = append(opts, compiler.WithCancel(cancelFn))
		}
		p, err = s.compilerReaderFn(chunkName, br, opts...)
		if err != nil {
			return NilValue(), err
		}
	} else {
		// Custom host compiler registered via SetCompiler: read bounded stream and delegate.
		data, rerr := s.readBoundedStream(br)
		if rerr != nil {
			return NilValue(), rerr
		}
		p, err = s.compilerFn(chunkName, string(data))
		if err != nil {
			return NilValue(), err
		}
	}
	s.tempBytes -= streamTempBytes
	streamTempBytes = 0
	cl, lerr := s.Load(p)
	if lerr != nil {
		return NilValue(), lerr
	}
	if hasEnv {
		if err := s.setChunkEnv(cl, env); err != nil {
			return NilValue(), err
		}
	}
	return ClosureValue(cl), nil
}

func (s *State) readBoundedStream(r io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	var readBytes int64
	var reads int64
	defer func() {
		s.tempBytes -= readBytes
	}()
	cancelFn := s.nativeCancelFunc()
	var tmp [4096]byte
	for {
		n, err := r.Read(tmp[:])
		reads++
		if n > 0 {
			if merr := s.checkMem(int64(n)); merr != nil {
				return nil, merr
			}
			prevStride := readBytes / 4096
			buf.Write(tmp[:n])
			readBytes += int64(n)
			s.tempBytes += int64(n)
			if cancelFn != nil && (readBytes/4096 > prevStride || (reads&63) == 0) {
				if cerr := cancelFn(); cerr != nil {
					return nil, cerr
				}
			}
		} else if cancelFn != nil && (reads&63) == 0 {
			if cerr := cancelFn(); cerr != nil {
				return nil, cerr
			}
		}
		if errors.Is(err, io.EOF) {
			return buf.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func (s *State) internErrStr(msg string) Value {
	if ls, err := s.TryIntern(msg); err == nil {
		return StringValue(ls)
	}
	return StringValue(s.intern.Intern("not enough memory"))
}

func nativeLoad(s *State, args []Value) ([]Value, error) {
	// Match PUC-Rio lbaselib.c:390-407 exact validation order:
	// check whether #1 is string/number (no error yet) -> #3 mode -> #2 chunkname -> #1 function.
	isStr := len(args) >= 1 && (args[0].IsString() || args[0].IsNumber())
	mode := "bt"
	if len(args) >= 3 && !args[2].IsNil() {
		if !args[2].IsString() && !args[2].IsNumber() {
			return nil, fmt.Errorf("bad argument #3 to 'load' (string expected, got %s)", s.objTypeName(args[2]))
		}
		mode = s.FormatValue(args[2])
		if nul, cerr := indexByteWithCancel(mode, 0, s.nativeCancelFunc()); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			mode = mode[:nul]
		}
		// Lua 5.5 rejects fixed-buffer mode 'B' from Lua scripts (lbaselib.c:342-349).
		hasB, cerr := containsByteWithCancel(mode, 'B', s.nativeCancelFunc())
		if cerr != nil {
			return nil, cerr
		}
		if hasB {
			return nil, fmt.Errorf("bad argument #3 to 'load' (invalid mode)")
		}
	}
	var strSrc string
	chunkName := "=(load)"
	if isStr {
		strSrc = s.FormatValue(args[0])
		chunkName = strSrc
	}
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #2 to 'load' (string expected, got %s)", s.objTypeName(args[1]))
		}
		chunkName = s.FormatValue(args[1])
	}
	if !isStr {
		if len(args) == 0 || !args[0].IsFunction() {
			got := "no value"
			if len(args) >= 1 {
				got = s.objTypeName(args[0])
			}
			return nil, fmt.Errorf("bad argument #1 to 'load' (function expected, got %s)", got)
		}
	}
	hasEnv := len(args) >= 4
	env := NilValue()
	if hasEnv {
		env = args[3]
	}
	var fn Value
	var err error
	if isStr {
		fn, err = s.loadChunkString(strSrc, chunkName, mode, env, hasEnv, false)
	} else {
		lr := &luaFuncReader{s: s, fn: args[0]}
		fn, err = s.loadChunkReader(lr, chunkName, mode, env, hasEnv, false)
	}
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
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
	return []Value{fn}, nil
}

func (s *State) checkPreCancel() error {
	if s.abortErr != nil {
		return s.abortErr
	}
	if s.insnLimit > 0 && s.insnCount >= s.insnLimit {
		s.abortErr = ErrInstructionLimit
		return ErrInstructionLimit
	}
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			s.abortErr = err
			return err
		}
	}
	return nil
}

// compilerNestingOpt wires compiler enterLevel/leaveLevel into the State's shared nesting
// budget (matching PUC-Rio lparser.c:570 enterlevel -> luaE_incCstack).
func (s *State) compilerNestingOpt() (compiler.Option, func()) {
	savedNesting := s.nesting
	opt := compiler.WithNestingCheck(
		func() error {
			s.nesting++
			return s.checkNesting(s.nesting + s.countProtectedFrames(s.cur()))
		},
		func() {
			s.nesting--
		},
	)
	return opt, func() {
		s.nesting = savedNesting
	}
}

// CompileString compiles Lua 5.5.1 source text into a verified *bytecode.Proto while
// honoring the State's memory limit, cancellation context, and instruction budget.
func (s *State) CompileString(name, src string) (*bytecode.Proto, error) {
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	var compileTempBytes int64
	defer func() {
		s.tempBytes -= compileTempBytes
	}()
	ccallOpt, ccallCleanup := s.compilerNestingOpt()
	defer ccallCleanup()
	opts := []compiler.Option{ccallOpt}
	if s.memLimit > 0 {
		opts = append(opts, compiler.WithMemoryCheck(func(n int64) error {
			if n <= compileTempBytes {
				return nil
			}
			delta := n - compileTempBytes
			if merr := s.checkMem(delta); merr != nil {
				return merr
			}
			compileTempBytes = n
			s.tempBytes += delta
			return nil
		}))
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		opts = append(opts, compiler.WithCancel(cancelFn))
	}
	return compiler.Compile(name, src, opts...)
}

// CompileReader streams Lua 5.5.1 source text from r into a verified *bytecode.Proto while
// honoring the State's memory limit, cancellation context, and instruction budget.
func (s *State) CompileReader(name string, r io.Reader) (*bytecode.Proto, error) {
	if r == nil {
		return nil, fmt.Errorf("cannot read %s: nil reader", name)
	}
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	var compileTempBytes int64
	defer func() {
		s.tempBytes -= compileTempBytes
	}()
	ccallOpt, ccallCleanup := s.compilerNestingOpt()
	defer ccallCleanup()
	opts := []compiler.Option{ccallOpt}
	if s.memLimit > 0 {
		opts = append(opts, compiler.WithMemoryCheck(func(n int64) error {
			if n <= compileTempBytes {
				return nil
			}
			delta := n - compileTempBytes
			if merr := s.checkMem(delta); merr != nil {
				return merr
			}
			compileTempBytes = n
			s.tempBytes += delta
			return nil
		}))
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		opts = append(opts, compiler.WithCancel(cancelFn))
	}
	return compiler.CompileReader(name, r, opts...)
}

// LoadChunk loads a text or binary Lua 5.5.1 chunk from raw bytes, stripping UTF-8 BOM
// and an initial '#' comment line per Lua 5.5 lauxlib.c:luaL_loadfilex.
func (s *State) LoadChunk(data []byte, chunkName string) (Value, error) {
	data = stripBOMAndShebang(data)
	return s.loadChunkBytes(data, chunkName, "bt", NilValue(), false)
}

// LoadTextChunk loads a text-only Lua 5.5.1 chunk from raw bytes without stripping BOM or '#'
// (matching PUC-Rio luaL_loadbufferx(..., "t") used by lua.c -e, LUA_INIT, and REPL).
func (s *State) LoadTextChunk(data []byte, chunkName string) (Value, error) {
	return s.loadChunkBytes(data, chunkName, "t", NilValue(), false)
}

// LoadChunkReader streams a text or binary Lua 5.5.1 chunk from r without materializing
// the entire input buffer in memory, stripping UTF-8 BOM and an initial '#' comment line.
func (s *State) LoadChunkReader(r io.Reader, chunkName string) (Value, error) {
	if r == nil {
		return NilValue(), fmt.Errorf("cannot read %s: nil reader", chunkName)
	}
	return s.loadChunkReader(r, chunkName, "bt", NilValue(), false, true)
}

func stripBOMAndShebang(data []byte) []byte {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if len(data) > 0 && data[0] == '#' {
		if nl := bytes.IndexByte(data, '\n'); nl < 0 {
			// Match lauxlib.c:838-839: preserve line 2 offset even without trailing newline.
			return []byte{'\n'}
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

func nativeLoadFile(s *State, args []Value) ([]Value, error) {
	// Match PUC-Rio lbaselib.c:352-358: validate #1 (fname) BEFORE #2 (mode).
	chunkName := "=stdin"
	var fname string
	hasFname := len(args) >= 1 && !args[0].IsNil()
	if hasFname {
		if !args[0].IsString() && !args[0].IsNumber() {
			return nil, fmt.Errorf("bad argument #1 to 'loadfile' (string expected, got %s)", s.objTypeName(args[0]))
		}
		fname = s.FormatValue(args[0])
		if nul := strings.IndexByte(fname, 0); nul >= 0 {
			fname = fname[:nul]
		}
		chunkName = "@" + fname
	}
	mode := "bt"
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #2 to 'loadfile' (string expected, got %s)", s.objTypeName(args[1]))
		}
		mode = s.FormatValue(args[1])
		if nul, cerr := indexByteWithCancel(mode, 0, s.nativeCancelFunc()); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			mode = mode[:nul]
		}
		hasB, cerr := containsByteWithCancel(mode, 'B', s.nativeCancelFunc())
		if cerr != nil {
			return nil, cerr
		}
		if hasB {
			return nil, fmt.Errorf("bad argument #2 to 'loadfile' (invalid mode)")
		}
	}
	var r io.Reader
	var f *os.File
	if !hasFname {
		// Pass io.stdin's *bufio.Reader directly so loadChunkReader reuses its buffer without
		// creating a second read-ahead buffer that would consume bytes past the chunk.
		r = s.StdinReader()
	} else {
		var err error
		f, err = os.Open(fname)
		if err != nil {
			return []Value{NilValue(), s.internErrStr(fmt.Sprintf("cannot open %s", formatOSErr(err)))}, nil
		}
		defer f.Close()
		r = fileErrReader{r: f}
	}
	hasEnv := len(args) >= 3
	env := NilValue()
	if hasEnv {
		env = args[2]
	}
	fn, err := s.loadChunkReader(r, chunkName, mode, env, hasEnv, true)
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
			return nil, err
		}
		var le *LuaError
		if errors.As(err, &le) {
			return []Value{NilValue(), le.Val}, nil
		}
		var fre loadFileReadErr
		if errors.As(err, &fre) {
			target := "stdin"
			if fname != "" {
				target = fname
			}
			return []Value{NilValue(), s.internErrStr(fmt.Sprintf("cannot read %s: %s", target, fre.err.Error()))}, nil
		}
		return []Value{NilValue(), s.internErrStr(err.Error())}, nil
	}
	return []Value{fn}, nil
}

// dofileArgs truncates dofile arguments to the single optional filename parameter
// matching PUC-Rio lbaselib.c:luaB_dofile (lua_settop(L, 1); luaL_loadfilex(L, fname, "bt")).
func dofileArgs(args []Value) []Value {
	if len(args) > 1 {
		return args[:1]
	}
	return args
}

func nativeDoFile(s *State, args []Value) ([]Value, error) {
	res, err := nativeLoadFile(s, dofileArgs(args))
	if err != nil {
		return nil, err
	}
	if res[0].IsNil() {
		return nil, &LuaError{Val: res[1]}
	}
	return s.Call(res[0])
}

// --- io library ---

func (s *State) initIOLib() *Table {
	fileMT := s.newLibTable(0, 12)
	if fileMT == nil {
		return nil
	}
	pinMT := s.pinRuntime(TableValue(fileMT))
	defer s.unpinRuntime(pinMT)

	fileMethods := s.newLibTable(0, 10)
	if fileMethods == nil {
		return nil
	}
	pinMethods := s.pinRuntime(TableValue(fileMethods))
	defer s.unpinRuntime(pinMethods)

	s.registerFunc(fileMethods, "read", intrNone, nativeFileRead)
	s.registerFunc(fileMethods, "write", intrNone, nativeFileWrite)
	s.registerFunc(fileMethods, "close", intrNone, nativeFileClose)
	s.registerFunc(fileMethods, "flush", intrNone, nativeFileFlush)
	s.registerFunc(fileMethods, "seek", intrNone, nativeFileSeek)
	s.registerFunc(fileMethods, "lines", intrNone, nativeFileLines)
	s.registerFunc(fileMethods, "setvbuf", intrNone, nativeFileSetvbuf)
	if s.memExceeded {
		return nil
	}

	fileMT.RawSetStr(s, s.intern.tms[TMIndex], TableValue(fileMethods))
	if s.memExceeded {
		return nil
	}
	fileMT.RawSetStr(s, s.intern.Intern("__name"), StringValue(s.intern.Intern("FILE*")))
	s.registerFunc(fileMT, "__tostring", intrNone, nativeFileToString)
	s.registerFunc(fileMT, "__close", intrNone, nativeFileGCClose)
	s.registerFunc(fileMT, "__gc", intrNone, nativeFileGCClose)
	if s.memExceeded {
		return nil
	}
	prevFileMeta := s.fileMetaRef
	s.fileMetaRef = fileMT.self
	fileMT.markProto(s)

	stdinUD := s.newFileUD(&luaFile{f: os.Stdin, isStd: true})
	pinIn := s.pinRuntime(stdinUD)
	defer s.unpinRuntime(pinIn)
	stdoutUD := s.newFileUD(&luaFile{f: os.Stdout, isStd: true})
	pinOut := s.pinRuntime(stdoutUD)
	defer s.unpinRuntime(pinOut)
	stderrUD := s.newFileUD(&luaFile{f: os.Stderr, isStd: true})
	pinErr := s.pinRuntime(stderrUD)
	defer s.unpinRuntime(pinErr)
	if s.memExceeded {
		s.fileMetaRef = prevFileMeta
		return nil
	}

	ioTbl := s.newLibTable(0, 16)
	if ioTbl == nil {
		s.fileMetaRef = prevFileMeta
		return nil
	}
	pinIO := s.pinRuntime(TableValue(ioTbl))
	defer s.unpinRuntime(pinIO)
	ioTbl.RawSetStr(s, s.intern.Intern("stdin"), stdinUD)
	if !s.memExceeded {
		ioTbl.RawSetStr(s, s.intern.Intern("stdout"), stdoutUD)
	}
	if !s.memExceeded {
		ioTbl.RawSetStr(s, s.intern.Intern("stderr"), stderrUD)
	}
	s.registerFunc(ioTbl, "open", intrNone, nativeIOOpen)
	s.registerFunc(ioTbl, "close", intrNone, nativeIOClose)
	s.registerFunc(ioTbl, "input", intrNone, nativeIOInput)
	s.registerFunc(ioTbl, "output", intrNone, nativeIOOutput)
	s.registerFunc(ioTbl, "read", intrNone, nativeIORead)
	s.registerFunc(ioTbl, "write", intrNone, nativeIOWrite)
	s.registerFunc(ioTbl, "flush", intrNone, nativeIOFlush)
	s.registerFunc(ioTbl, "lines", intrNone, nativeIOLines)
	s.registerFunc(ioTbl, "tmpfile", intrNone, nativeIOTmpfile)
	s.registerFunc(ioTbl, "type", intrNone, nativeIOType)
	s.registerFunc(ioTbl, "popen", intrNone, nativeIOPopen)
	if s.memExceeded {
		s.fileMetaRef = prevFileMeta
		return nil
	}
	s.stdinRef = stdinUD.Ref()
	s.stdoutRef = stdoutUD.Ref()
	s.stderrRef = stderrUD.Ref()
	s.stdinInput = stdinUD
	s.defaultInput = stdinUD
	s.defaultOutput = stdoutUD
	// Register FILE* metatable and default streams in the Lua registry
	// (matching PUC-Rio liolib.c:798,824-837).
	if reg := s.registry(); reg != nil {
		reg.RawSetStr(s, s.intern.Intern("FILE*"), TableValue(fileMT))
		if !s.memExceeded {
			reg.RawSetStr(s, s.intern.Intern("_IO_input"), stdinUD)
		}
		if !s.memExceeded {
			reg.RawSetStr(s, s.intern.Intern("_IO_output"), stdoutUD)
		}
		if s.memExceeded {
			s.fileMetaRef = prevFileMeta
			return nil
		}
	}
	return ioTbl
}

func (s *State) getIOFile(regKey string, fallback Value) Value {
	if reg := s.registry(); reg != nil {
		if k, ok := s.LookupString(regKey); ok {
			if v := reg.RawGetStr(s, k); !v.IsNil() {
				return v
			}
		}
	}
	return fallback
}

func (s *State) setIOFile(regKey string, dst *Value, v Value) {
	*dst = v
	if reg := s.registry(); reg != nil {
		reg.RawSetStr(s, s.intern.Intern(regKey), v)
	}
}

func (s *State) allocFileUD(lf *luaFile) (Value, error) {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
	if err != nil {
		return NilValue(), s.memError()
	}
	u := arena.AsSmall[Userdata](s.arena, ref)
	u.self = ref
	u.metaRef = s.fileMetaRef
	u.dataRef = s.goRefs.Alloc(lf)
	if !lf.isStd {
		fi := &fileInner{f: lf.f, w: lf.w, cmd: lf.cmd, removePath: lf.removePath}
		lf.inner = fi
		runtime.AddCleanup(lf, cleanupFileInner, fi)
		s.openFiles = append(s.openFiles, fi)
		if len(s.openFiles)&63 == 0 {
			s.compactOpenFiles()
		}
		extra := lf.memBytes()
		s.extraMemBytes += extra
		s.collector.AddDebt(extra)
	}
	if mt := s.fileMeta(); mt != nil {
		s.registerFinalizable(u.self, mt)
	}
	return UserdataValue(u), nil
}

func (s *State) newFileUD(lf *luaFile) Value {
	v, err := s.allocFileUD(lf)
	if err != nil {
		panic(err)
	}
	return v
}

func (s *State) tryNewFileUD(lf *luaFile) (Value, error) {
	closeFailed := func() {
		if !lf.isStd {
			if lf.f != nil {
				_ = lf.f.Close()
			}
			if lf.cmd != nil {
				if lf.cmd.Process != nil {
					if lf.cmd.Cancel != nil {
						_ = lf.cmd.Cancel()
					} else {
						_ = lf.cmd.Process.Kill()
					}
				}
				_ = lf.cmd.Wait()
			}
			if lf.removePath != "" {
				_ = os.Remove(lf.removePath)
				lf.removePath = ""
			}
			lf.w = nil
			lf.r = nil
		}
	}
	if s.memLimit > 0 {
		if err := s.checkMem(int64(unsafe.Sizeof(Userdata{})) + lf.memBytes()); err != nil {
			closeFailed()
			return NilValue(), err
		}
	}
	v, err := s.allocFileUD(lf)
	if err != nil {
		closeFailed()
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
}

func (s *State) flushOpenFiles() {
	for i := len(s.openFiles) - 1; i >= 0; i-- {
		_ = s.openFiles[i].flush()
	}
	if lf, ok := s.asLuaFile(s.defaultOutput); ok && !lf.closed {
		_ = lf.flushWriter()
	}
	if env := s.GlobalEnv(); env != nil {
		if ioVal := env.RawGetStr(s, s.intern.Intern("io")); ioVal.IsTable() {
			ioTbl := s.asTable(ioVal)
			for _, name := range [...]string{"stdout", "stderr"} {
				if lf, ok := s.asLuaFile(ioTbl.RawGetStr(s, s.intern.Intern(name))); ok && !lf.closed {
					_ = lf.flushWriter()
				}
			}
		}
	}
}

func (s *State) closeOpenFiles() {
	for i := len(s.openFiles) - 1; i >= 0; i-- {
		_ = s.openFiles[i].flushAndClose()
	}
	s.openFiles = nil
}

func (s *State) asLuaFile(v Value) (*luaFile, bool) {
	if !v.IsUserdata() {
		return nil, false
	}
	return s.UserdataData[*luaFile](s.asUserdata(v))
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
	ls, ierr := s.TryIntern(formatOSErr(err))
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
	for len(rest) > 0 && rest[0] == 'b' {
		rest = rest[1:]
	}
	return len(rest) == 0
}

func openFileWithMode(filename, mode string) (*luaFile, error) {
	m := strings.TrimRight(mode, "b")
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
	lf := &luaFile{f: f}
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
	if nul := strings.IndexByte(filename, 0); nul >= 0 {
		filename = filename[:nul]
	}
	mode := "r"
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #2 to 'open' (string expected, got %s)", s.objTypeName(args[1]))
		}
		mode = s.FormatValue(args[1])
		if nul, cerr := indexByteWithCancel(mode, 0, s.nativeCancelFunc()); cerr != nil {
			return nil, cerr
		} else if nul >= 0 {
			mode = mode[:nul]
		}
	}
	if !isValidIOMode(mode) {
		return nil, fmt.Errorf("bad argument #2 to 'open' (invalid mode)")
	}
	lf, err := openFileWithMode(filename, mode)
	if err != nil {
		return ioFail(s, err)
	}
	ud, err := s.tryNewFileUD(lf)
	if err != nil {
		return nil, err
	}
	return []Value{ud}, nil
}

func nativeIOClose(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nativeFileClose(s, []Value{s.getIOFile("_IO_output", s.defaultOutput)})
	}
	return nativeFileClose(s, []Value{args[0]})
}

func nativeIOInput(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{s.getIOFile("_IO_input", s.defaultInput)}, nil
	}
	if args[0].IsString() || args[0].IsNumber() {
		fname := s.FormatValue(args[0])
		lf, err := openFileWithMode(fname, "r")
		if err != nil {
			return nil, fmt.Errorf("cannot open file '%s' (%v)", fname, err)
		}
		ud, err := s.tryNewFileUD(lf)
		if err != nil {
			return nil, err
		}
		s.setIOFile("_IO_input", &s.defaultInput, ud)
		return []Value{ud}, nil
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'input' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	s.setIOFile("_IO_input", &s.defaultInput, args[0])
	return []Value{args[0]}, nil
}

func nativeIOOutput(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{s.getIOFile("_IO_output", s.defaultOutput)}, nil
	}
	if args[0].IsString() || args[0].IsNumber() {
		fname := s.FormatValue(args[0])
		lf, err := openFileWithMode(fname, "w")
		if err != nil {
			return nil, fmt.Errorf("cannot open file '%s' (%v)", fname, err)
		}
		ud, err := s.tryNewFileUD(lf)
		if err != nil {
			return nil, err
		}
		s.setIOFile("_IO_output", &s.defaultOutput, ud)
		return []Value{ud}, nil
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'output' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	s.setIOFile("_IO_output", &s.defaultOutput, args[0])
	return []Value{args[0]}, nil
}

func nativeIORead(s *State, args []Value) ([]Value, error) {
	inFile := s.getIOFile("_IO_input", s.defaultInput)
	if lf, ok := s.asLuaFile(inFile); !ok || lf.closed {
		return nil, fmt.Errorf("default input file is closed")
	}
	all := make([]Value, 1+len(args))
	all[0] = inFile
	copy(all[1:], args)
	return nativeFileRead(s, all)
}

func nativeIOWrite(s *State, args []Value) ([]Value, error) {
	outFile := s.getIOFile("_IO_output", s.defaultOutput)
	if lf, ok := s.asLuaFile(outFile); !ok || lf.closed {
		return nil, fmt.Errorf("default output file is closed")
	}
	all := make([]Value, 1+len(args))
	all[0] = outFile
	copy(all[1:], args)
	return nativeFileWrite(s, all)
}

func nativeIOFlush(s *State, _ []Value) ([]Value, error) {
	return nativeFileFlush(s, []Value{s.getIOFile("_IO_output", s.defaultOutput)})
}

func nativeIOTmpfile(s *State, _ []Value) ([]Value, error) {
	f, err := os.CreateTemp("", "moelua-tmp-*")
	if err != nil {
		return ioFail(s, err)
	}
	var remPath string
	if os.Remove(f.Name()) != nil {
		// On Windows, unlinking an open handle fails; record path to remove on close/cleanup.
		remPath = f.Name()
	}
	lf := &luaFile{
		f:          f,
		w:          bufio.NewWriter(f),
		bufMode:    bufModeFull,
		removePath: remPath,
	}
	ud, err := s.tryNewFileUD(lf)
	if err != nil {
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
		return []Value{StringValue(s.intern.Intern("closed file"))}, nil
	}
	return []Value{StringValue(s.intern.Intern("file"))}, nil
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

func execResult(s *State, err error) []Value {
	if err == nil {
		return []Value{TrueValue(), StringValue(s.intern.Intern("exit")), IntValue(0)}
	}
	if ee, ok := err.(*exec.ExitError); ok {
		kind, code := execExitInfo(ee)
		return []Value{NilValue(), StringValue(s.intern.Intern(kind)), IntValue(code)}
	}
	return []Value{NilValue(), StringValue(s.intern.Intern("exit")), IntValue(1)}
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
	if nul := strings.IndexByte(prog, 0); nul >= 0 {
		prog = prog[:nul]
	}
	mode := "r"
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #2 to 'popen' (string expected, got %s)", s.objTypeName(args[1]))
		}
		mode = s.FormatValue(args[1])
		if nul := strings.IndexByte(mode, 0); nul >= 0 {
			mode = mode[:nul]
		}
		if !validPopenMode(mode) {
			return nil, fmt.Errorf("bad argument #2 to 'popen' (invalid mode)")
		}
	}
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		if cerr := cancelFn(); cerr != nil {
			return nil, cerr
		}
	}
	if s.memLimit > 0 {
		// Pre-check file userdata budget before spawning a child OS process.
		if err := s.checkMem(128); err != nil {
			return nil, err
		}
	}
	// Flush buffered output streams before spawning the child process
	// (matches Lua 5.5 liolib.c:l_popen calling fflush(NULL) before popen).
	s.flushOpenFiles()
	// Clone prog because exec.Cmd persists on luaFile across GC cycles.
	cmd := shellCommand(s.ctx, strings.Clone(prog))
	s.inheritedStdStreams(cmd)
	var f *os.File
	if mode[0] == 'w' {
		pr, pw, perr := os.Pipe()
		if perr != nil {
			return ioFail(s, perr)
		}
		cmd.Stdin = pr
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			return ioFail(s, err)
		}
		_ = pr.Close()
		f = pw
	} else {
		pr, pw, perr := os.Pipe()
		if perr != nil {
			return ioFail(s, perr)
		}
		cmd.Stdout = pw
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			return ioFail(s, err)
		}
		_ = pw.Close()
		f = pr
	}
	ud, err := s.tryNewFileUD(&luaFile{f: f, cmd: cmd})
	if err != nil {
		// tryNewFileUD already closed f and terminated+reaped cmd on allocation error.
		return nil, err
	}
	return []Value{ud}, nil
}

func nativeFileToString(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to '__tostring' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to '__tostring' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return []Value{StringValue(s.intern.Intern("file (closed)"))}, nil
	}
	ls, err := s.TryIntern(fmt.Sprintf("file (%p)", lf))
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

func nativeFileClose(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'close' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'close' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if lf.isStd {
		// Per Lua 5.5 liolib.c:io_noclose: returns exactly 2 values (fail, "cannot close standard file").
		return []Value{NilValue(), StringValue(s.intern.Intern("cannot close standard file"))}, nil
	}
	freed := lf.memBytes()
	isPipe := lf.cmd != nil
	err := lf.closeFile()
	if freed > 0 {
		s.subExtraMem(freed)
	}
	if isPipe && s.ctx != nil {
		if cerr := s.ctx.Err(); cerr != nil {
			s.abortErr = cerr
			return nil, cerr
		}
	}
	if isPipe {
		return execResult(s, err), nil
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
		freed := lf.memBytes()
		_ = lf.closeFile()
		if freed > 0 {
			s.subExtraMem(freed)
		}
	}
	return nil, nil
}

func nativeFileFlush(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'flush' (FILE* expected, got no value)")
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
		return nil, fmt.Errorf("bad argument #1 to 'setvbuf' (FILE* expected, got no value)")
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
	if nul := strings.IndexByte(mode, 0); nul >= 0 {
		mode = mode[:nul]
	}
	switch mode {
	case "no", "full", "line":
	default:
		return nil, fmt.Errorf("bad argument #2 to 'setvbuf' (invalid option '%s')", mode)
	}
	sz := int64(4096)
	if len(args) >= 3 && !args[2].IsNil() {
		v, ok, nonInt, err := s.coerceIntKind(args[2])
		if err != nil {
			return nil, err
		}
		if !ok {
			if nonInt {
				return nil, fmt.Errorf("bad argument #3 to 'setvbuf' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #3 to 'setvbuf' (number expected, got %s)", s.objTypeName(args[2]))
		}
		if v < 0 && mode != "no" {
			return ioFail(s, os.ErrInvalid)
		}
		if v > 0 {
			sz = v
		}
	}
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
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
			s.extraMemBytes += delta
			s.collector.AddDebt(delta)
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
		frames := th.framesSlice(s.arena)
		idx := th.nframe - 1
		if frames[idx].kind == frameNative && idx > 0 {
			idx--
		}
		if frames[idx].kind == frameLua {
			if _, nw := s.funcNameFromCallerFrame(&frames[idx]); nw == "method" {
				return n - 1
			}
		}
	}
	return n
}

func nativeFileSeek(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'seek' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'seek' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
	whence := io.SeekCurrent
	offset := int64(0)
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #%d to 'seek' (string expected, got %s)", s.methodArgNum(2), s.objTypeName(args[1]))
		}
		opt := s.FormatValue(args[1])
		if nul := strings.IndexByte(opt, 0); nul >= 0 {
			opt = opt[:nul]
		}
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
		var err error
		offset, err = s.checkIntArg(args[2], s.methodArgNum(3), "seek")
		if err != nil {
			return nil, err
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
	if lf, ok := s.asLuaFile(s.stdinInput); ok && !lf.closed && lf.f != nil {
		r, err := s.ensureFileReader(lf)
		if err != nil {
			return "", err
		}
		return r.ReadString('\n')
	}
	return "", io.EOF
}

// StdinReader returns the buffered io.Reader backing the State's original io.stdin
// so streaming script loads (`loadfile()`, `moelua -`) share buffering with earlier
// `io.read` calls without draining all of stdin into memory up front.
func (s *State) StdinReader() io.Reader {
	if lf, ok := s.asLuaFile(s.stdinInput); ok && !lf.closed && lf.f != nil {
		if r, err := s.ensureFileReader(lf); err == nil {
			return r
		}
		return lf.f
	}
	return bytes.NewReader(nil)
}

// ReadAllStdin reads all remaining bytes from the State's original io.stdin reader
// so stdin scripts (`moelua -` / piped stdin) consume any bytes buffered by earlier
// `-e` / `LUA_INIT` stdin reads instead of bypassing them.
func (s *State) ReadAllStdin() ([]byte, error) {
	if lf, ok := s.asLuaFile(s.stdinInput); ok && !lf.closed && lf.f != nil {
		r, err := s.ensureFileReader(lf)
		if err != nil {
			return nil, err
		}
		if s.memLimit <= 0 {
			return io.ReadAll(r)
		}
		var buf bytes.Buffer
		var readBytes int64
		defer func() {
			s.tempBytes -= readBytes
		}()
		var tmp [4096]byte
		for {
			n, err := r.Read(tmp[:])
			if n > 0 {
				if merr := s.checkMem(int64(n)); merr != nil {
					return nil, merr
				}
				buf.Write(tmp[:n])
				readBytes += int64(n)
				s.tempBytes += int64(n)
			}
			if err == io.EOF {
				return buf.Bytes(), nil
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}

// ioReadErr wraps an OS-level I/O error (distinct from bad-argument format errors).
type ioReadErr struct{ err error }

func (e ioReadErr) Error() string { return e.err.Error() }

// readBoundedLine reads one line in bufio-sized fragments, checking each fragment against the
// memory limit (when set) and polling execution controls (context deadline / instruction limit).
func readBoundedLine(s *State, r *bufio.Reader, keepNL bool) (string, bool, error) {
	var buf bytes.Buffer
	cancelFn := s.nativeCancelFunc()
	for {
		// Poll only once a line spans multiple fragments so short-line reads are not charged.
		if cancelFn != nil && buf.Len() > 0 {
			if cerr := cancelFn(); cerr != nil {
				return "", false, cerr
			}
		}
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 {
			if s.memLimit > 0 {
				if merr := s.checkMem(int64(buf.Len()) + int64(len(frag)) + 64); merr != nil {
					return "", false, merr
				}
			}
			buf.Write(frag)
		}
		if err == nil {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return "", false, cerr
				}
			}
			line := buf.String()
			if !keepNL {
				line = strings.TrimSuffix(line, "\n")
			}
			return line, true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return "", false, cerr
				}
			}
			if buf.Len() == 0 {
				return "", false, nil
			}
			line := buf.String()
			if !keepNL {
				line = strings.TrimSuffix(line, "\n")
			}
			return line, true, nil
		}
		if s.ctx != nil {
			if cerr := s.ctx.Err(); cerr != nil {
				s.abortErr = cerr
				return "", false, cerr
			}
		}
		return "", false, ioReadErr{err}
	}
}

// readBoundedAll reads to EOF in chunks, checking each chunk against the memory limit (when set)
// and polling execution controls (context deadline / instruction limit).
func readBoundedAll(s *State, r *bufio.Reader) (string, error) {
	var buf bytes.Buffer
	var chunk [32768]byte
	cancelFn := s.nativeCancelFunc()
	for {
		if cancelFn != nil && buf.Len() > 0 {
			if cerr := cancelFn(); cerr != nil {
				return "", cerr
			}
		}
		n, err := r.Read(chunk[:])
		if n > 0 {
			if s.memLimit > 0 {
				if merr := s.checkMem(int64(buf.Len()) + int64(n) + 64); merr != nil {
					return "", merr
				}
			}
			buf.Write(chunk[:n])
		}
		if err == io.EOF {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return "", cerr
				}
			}
			return buf.String(), nil
		}
		if err != nil {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return "", cerr
				}
			}
			return "", ioReadErr{err}
		}
	}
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
				if s.ctx != nil {
					if cerr := s.ctx.Err(); cerr != nil {
						s.abortErr = cerr
						return NilValue(), false, cerr
					}
				}
				if errors.Is(err, io.EOF) {
					return NilValue(), false, nil
				}
				return NilValue(), false, ioReadErr{err}
			}
			return StringValue(s.intern.Intern("")), true, nil
		}
		// liolib.c:582-584 casts n to size_t, then read_chars -> luaL_prepbuffsize
		// (lauxlib.c:561) rejects sz >= MAX_SIZE before allocating the block.
		if n < 0 || n == math.MaxInt64 {
			return NilValue(), false, luastdlib.ErrStringTooLarge
		}
		if s.memLimit > 0 {
			if err := s.checkMem(n); err != nil {
				return NilValue(), false, err
			}
		}
		if n <= 65536 {
			buf := make([]byte, n)
			got, err := io.ReadFull(r, buf)
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return NilValue(), false, cerr
				}
			}
			if got == 0 && err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return NilValue(), false, nil
				}
				return NilValue(), false, ioReadErr{err}
			}
			ls, ierr := s.TryIntern(string(buf[:got]))
			if ierr != nil {
				return NilValue(), false, ierr
			}
			return StringValue(ls), true, nil
		}
		var out bytes.Buffer
		var readBytes int64
		defer func() {
			s.tempBytes -= readBytes
		}()
		var chunk [32768]byte
		rem := n
		cancelFn := s.nativeCancelFunc()
		for rem > 0 {
			if cancelFn != nil && rem < n {
				if cerr := cancelFn(); cerr != nil {
					return NilValue(), false, cerr
				}
			}
			want := min(rem, int64(len(chunk)))
			got, err := r.Read(chunk[:want])
			if got > 0 {
				if merr := s.checkMem(int64(got)); merr != nil {
					return NilValue(), false, merr
				}
				out.Write(chunk[:got])
				readBytes += int64(got)
				s.tempBytes += int64(got)
				rem -= int64(got)
			}
			if err != nil {
				if s.ctx != nil {
					if cerr := s.ctx.Err(); cerr != nil {
						s.abortErr = cerr
						return NilValue(), false, cerr
					}
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if out.Len() == 0 {
					return NilValue(), false, ioReadErr{err}
				}
				break
			}
		}
		if out.Len() == 0 {
			return NilValue(), false, nil
		}
		s.tempBytes -= readBytes
		readBytes = 0
		ls, ierr := s.TryIntern(out.String())
		if ierr != nil {
			return NilValue(), false, ierr
		}
		return StringValue(ls), true, nil
	}
	if !fmtArg.IsString() {
		return NilValue(), false, fmt.Errorf("string expected, got %s", s.objTypeName(fmtArg))
	}
	spec := strings.TrimPrefix(s.asString(fmtArg).Str(), "*")
	if len(spec) == 0 {
		return NilValue(), false, fmt.Errorf("invalid format")
	}
	switch spec[0] {
	case 'l', 'L':
		if s.memLimit > 0 || s.nativeCancelFunc() != nil {
			line, ok, err := readBoundedLine(s, r, spec[0] == 'L')
			if err != nil || !ok {
				return NilValue(), false, err
			}
			ls, ierr := s.TryIntern(line)
			if ierr != nil {
				return NilValue(), false, ierr
			}
			return StringValue(ls), true, nil
		}
		line, err := r.ReadString('\n')
		if len(line) == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				return NilValue(), false, nil
			}
			return NilValue(), false, ioReadErr{err}
		}
		if spec[0] == 'l' {
			line = strings.TrimSuffix(line, "\n")
		}
		ls, ierr := s.TryIntern(line)
		if ierr != nil {
			return NilValue(), false, ierr
		}
		return StringValue(ls), true, nil
	case 'a':
		if s.memLimit > 0 || s.nativeCancelFunc() != nil {
			all, err := readBoundedAll(s, r)
			if err != nil {
				return NilValue(), false, err
			}
			ls, ierr := s.TryIntern(all)
			if ierr != nil {
				return NilValue(), false, ierr
			}
			return StringValue(ls), true, nil
		}
		all, err := io.ReadAll(r)
		if err != nil {
			return NilValue(), false, ioReadErr{err}
		}
		ls, ierr := s.TryIntern(string(all))
		if ierr != nil {
			return NilValue(), false, ierr
		}
		return StringValue(ls), true, nil
	case 'n':
		return readLuaNumber(s, r)
	default:
		return NilValue(), false, fmt.Errorf("invalid format '%s'", spec)
	}
}

// readLuaNumber implements exact PUC-Rio Lua 5.5 liolib.c:read_number state machine.
func readLuaNumber(s *State, r *bufio.Reader) (Value, bool, error) {
	// Skip leading whitespace, polling execution controls so long whitespace prefixes
	// cannot bypass context deadlines or instruction limits.
	var cur byte
	cancelFn := s.nativeCancelFunc()
	for skipped := 0; ; skipped++ {
		if cancelFn != nil && skipped&4095 == 4095 {
			if err := cancelFn(); err != nil {
				return NilValue(), false, err
			}
		}
		b, err := r.ReadByte()
		if err != nil {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return NilValue(), false, cerr
				}
			}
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
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'read' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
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
		v, _, err := readOneItem(s, lf, StringValue(s.intern.Intern("l")))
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
	baseTop := savedTop
	frames := th.framesSlice(s.arena)
	for fi := range th.nframe {
		cf := &frames[fi]
		if cl := s.frameClosure(cf); cl != nil {
			if end := cf.base + int(s.boundProtoOf(cl).proto.MaxStackSize); end > baseTop {
				baseTop = end
			}
		}
	}
	if err := th.ensureStack(s, baseTop+len(fmts)+2); err != nil {
		return nil, err
	}
	written := 0
	defer func() {
		if written > 0 {
			fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
		}
		th.top = savedTop
	}()
	cancelFn := s.nativeCancelFunc()
	for idx, f := range fmts {
		if cancelFn != nil && idx > 0 && (idx&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		v, ok, err := readOneItem(s, lf, f)
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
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
	return out, nil
}

func nativeFileWrite(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'write' (FILE* expected, got no value)")
	}
	lf, ok := s.asLuaFile(args[0])
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'write' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	const writeCancelChunk = 64 * 1024
	cancelFn := s.nativeCancelFunc()
	if cancelFn != nil {
		if err := s.checkPreCancel(); err != nil {
			return nil, err
		}
	}
	var totalBytes int64
	var bytesSincePoll int
	writeChunk := func(chunk string) ([]Value, error) {
		if lf.w != nil {
			n, err := lf.w.WriteString(chunk)
			totalBytes += int64(n)
			if err != nil {
				written := max(int64(0), totalBytes-int64(lf.w.Buffered()))
				lf.w.Reset(lf.f)
				res, ferr := ioFail(s, err)
				if ferr != nil {
					return nil, ferr
				}
				return append(res, IntValue(written)), nil
			}
			if lf.bufMode == bufModeLine && strings.ContainsRune(chunk, '\n') {
				if err := lf.w.Flush(); err != nil {
					written := max(int64(0), totalBytes-int64(lf.w.Buffered()))
					lf.w.Reset(lf.f)
					res, ferr := ioFail(s, err)
				if ferr != nil {
					return nil, ferr
				}
				return append(res, IntValue(written)), nil
				}
			}
			return nil, nil
		}
		n, err := lf.f.WriteString(chunk)
		totalBytes += int64(n)
		if err != nil {
			res, ferr := ioFail(s, err)
			if ferr != nil {
				return nil, ferr
			}
			return append(res, IntValue(totalBytes)), nil
		}
		return nil, nil
	}
	for i, a := range args[1:] {
		if !a.IsString() && !a.IsNumber() {
			return nil, fmt.Errorf("bad argument #%d to 'write' (string expected, got %s)", s.methodArgNum(i+2), s.objTypeName(a))
		}
		if cancelFn != nil && i > 0 && (i&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		str := s.FormatValue(a)
		if cancelFn == nil || (len(str) < writeCancelChunk && bytesSincePoll+len(str) < writeCancelChunk) {
			if cancelFn != nil {
				bytesSincePoll += len(str)
			}
			if fail, err := writeChunk(str); fail != nil || err != nil {
				return fail, err
			}
			continue
		}
		for off := 0; off < len(str); {
			end := min(off+writeCancelChunk, len(str))
			chunk := str[off:end]
			bytesSincePoll += len(chunk)
			if bytesSincePoll >= writeCancelChunk {
				bytesSincePoll = 0
				if err := cancelFn(); err != nil {
					return nil, err
				}
			}
			if fail, err := writeChunk(chunk); fail != nil || err != nil {
				return fail, err
			}
			off = end
		}
	}
	return []Value{args[0]}, nil
}

func makeLinesIter(s *State, fileVal Value, fmts []Value, autoClose bool) ([]Value, error) {
	// Match Lua 5.5 liolib.c:aux_lines upvalue layout:
	//   1) file handle
	//   2) number of format arguments
	//   3) boolean indicating whether to close on EOF
	//   4..3+n) format arguments
	upvals := make([]Value, 3+len(fmts))
	upvals[0] = fileVal
	upvals[1] = IntValue(int64(len(fmts)))
	upvals[2] = BoolValue(autoClose)
	copy(upvals[3:], fmts)
	var anRef arena.ObjRef
	nf := &NativeFunc{
		Name:        "io.lines_iter",
		NumUpvals:   uint8(len(upvals)),
		Collectable: true,
		upvals:      upvals,
		Fn: func(s *State, _ []Value) ([]Value, error) {
			uvs := arena.AsSmall[ArenaNative](s.arena, anRef).upvalsSlice(s.arena)
			curFileVal := uvs[0]
			curAutoClose := !uvs[2].IsFalsy()
			curFmts := uvs[3:]
			lf, ok := s.asLuaFile(curFileVal)
			if !ok || lf.closed {
				return nil, fmt.Errorf("file is already closed")
			}
			callArgs := make([]Value, 1+len(curFmts))
			callArgs[0] = curFileVal
			copy(callArgs[1:], curFmts)
			res, err := nativeFileRead(s, callArgs)
			if err != nil {
				return nil, err
			}
			if len(res) >= 2 && res[0].IsNil() && res[1].IsString() {
				// Propagate I/O error from f:lines() iterator (files.lua:386)!
				return nil, fmt.Errorf("%s", s.asString(res[1]).Str())
			}
			if len(res) == 0 || res[0].IsNil() {
				if curAutoClose && !lf.closed && !lf.isStd {
					freed := lf.memBytes()
					_ = lf.closeFile()
					s.subExtraMem(freed)
				}
				return []Value{NilValue()}, nil
			}
			return res, nil
		},
	}
	iterVal, err := s.TryAllocNative(nf)
	if err != nil {
		return nil, err
	}
	nf.upvals = nil
	anRef = iterVal.Ref()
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
	if !ok {
		return nil, fmt.Errorf("bad argument #1 to 'lines' (FILE* expected, got %s)", s.objTypeName(args[0]))
	}
	if lf.closed {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	if len(args)-1 > 250 {
		return nil, fmt.Errorf("too many arguments")
	}
	return makeLinesIter(s, args[0], args[1:], false)
}

func nativeIOLines(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		inFile := s.getIOFile("_IO_input", s.defaultInput)
		if lf, ok := s.asLuaFile(inFile); !ok || lf.closed {
			return nil, fmt.Errorf("default input file is closed")
		}
		var fmts []Value
		if len(args) > 1 {
			fmts = args[1:]
		}
		if len(fmts) > 250 {
			return nil, fmt.Errorf("too many arguments")
		}
		return makeLinesIter(s, inFile, fmts, false)
	}
	if !args[0].IsString() && !args[0].IsNumber() {
		return nil, fmt.Errorf("bad argument #1 to 'lines' (string expected, got %s)", s.objTypeName(args[0]))
	}
	if len(args)-1 > 250 {
		return nil, fmt.Errorf("too many arguments")
	}
	lf, err := openFileWithMode(s.FormatValue(args[0]), "r")
	if err != nil {
		return nil, fmt.Errorf("cannot open file '%s' (%v)", s.FormatValue(args[0]), err)
	}
	ud, err := s.tryNewFileUD(lf)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	s.PinTemp(ud)
	res, err := makeLinesIter(s, ud, args[1:], true)
	s.UnpinTemp(mark)
	if err != nil {
		freed := lf.memBytes()
		_ = lf.closeFile()
		s.subExtraMem(freed)
		return nil, err
	}
	return res, nil
}

// --- os library ---

func (s *State) initOSLib() *Table {
	osTbl := s.newLibTable(0, 12)
	if osTbl == nil {
		return nil
	}
	pin := s.pinRuntime(TableValue(osTbl))
	defer s.unpinRuntime(pin)
	s.registerFunc(osTbl, "clock", intrNone, nativeOSClock)
	s.registerFunc(osTbl, "time", intrNone, nativeOSTime)
	s.registerFunc(osTbl, "difftime", intrNone, nativeOSDiffTime)
	s.registerFunc(osTbl, "date", intrNone, nativeOSDate)
	s.registerFunc(osTbl, "getenv", intrNone, nativeOSGetEnv)
	s.registerFunc(osTbl, "remove", intrNone, nativeOSRemove)
	s.registerFunc(osTbl, "rename", intrNone, nativeOSRename)
	s.registerFunc(osTbl, "tmpname", intrNone, nativeOSTmpName)
	s.registerFunc(osTbl, "setlocale", intrNone, nativeOSSetLocale)
	s.registerFunc(osTbl, "execute", intrNone, nativeOSExecute)
	s.registerFunc(osTbl, "exit", intrNone, nativeOSExit)
	return osTbl
}

func nativeOSTime(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{IntValue(time.Now().Unix())}, nil
	}
	if !args[0].IsTable() {
		return nil, fmt.Errorf("bad argument #1 to 'time' (table expected, got %s)", s.objTypeName(args[0]))
	}
	tblVal := args[0]
	t := s.asTable(tblVal)
	readField := func(name string) (Value, error) {
		k := s.intern.Intern(name)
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
		iv, ok, err := s.coerceInt(v)
		if err != nil {
			return 0, err
		}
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
	// Post-normalization representable range check matching PUC-Rio loslib.c:365-368.
	if y := int64(tm.Year()) - 1900; y < math.MinInt32 || y > math.MaxInt32 {
		return nil, fmt.Errorf("time result cannot be represented in this installation")
	}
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
		if err := s.tableSetStr(tblVal, s.intern.Intern(nf.name), nf.val); err != nil {
			return nil, err
		}
	}
	unix := tm.Unix()
	// Match PUC-Rio loslib.c:366-368: ISO C mktime reserves (time_t)-1 as error sentinel.
	if unix == -1 {
		return nil, fmt.Errorf("time result cannot be represented in this installation")
	}
	return []Value{IntValue(unix)}, nil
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
	i, ok, nonInt, err := s.coerceIntKind(a)
	if err != nil {
		return 0, err
	}
	if ok {
		return i, nil
	}
	if nonInt {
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
	isUTC := false
	if strings.HasPrefix(fmtStr, "!") {
		isUTC = true
		fmtStr = fmtStr[1:]
	}
	tm := time.Now()
	if len(args) >= 2 && !args[1].IsNil() {
		sec, ok, nonInt, err := s.coerceIntKind(args[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			if nonInt {
				return nil, fmt.Errorf("bad argument #2 to 'date' (number has no integer representation)")
			}
			return nil, fmt.Errorf("bad argument #2 to 'date' (number expected, got %s)", s.objTypeName(args[1]))
		}
		// Match POSIX struct tm.tm_year (int32) representable range in loslib.c:os_date:
		// allow ±1 day around UTC bounds for non-UTC local timezones, apply '!' (UTC)
		// first, and enforce exact int32 tm_year bounds afterwards.
		const (
			minRepresentableUnix = -67768040609740800 - 86400
			maxRepresentableUnix = 67768036191676799 + 86400
		)
		if sec < minRepresentableUnix || sec > maxRepresentableUnix {
			return nil, fmt.Errorf("date result cannot be represented in this installation")
		}
		tm = time.Unix(sec, 0)
		if isUTC {
			tm = tm.UTC()
		}
		if y := int64(tm.Year()) - 1900; y < math.MinInt32 || y > math.MaxInt32 {
			return nil, fmt.Errorf("date result cannot be represented in this installation")
		}
	} else if isUTC {
		tm = tm.UTC()
	}
	cFmtPrefix := fmtStr
	if nul := strings.IndexByte(fmtStr, 0); nul >= 0 {
		cFmtPrefix = fmtStr[:nul]
	}
	if cFmtPrefix == "*t" {
		tbl, err := s.TryNewTable(0, 10)
		if err != nil {
			return nil, err
		}
		if s.memLimit > 0 {
			ref := s.Ref(TableValue(tbl))
			defer s.Unref(ref)
		}
		tbl.RawSetStr(s, s.intern.Intern("year"), IntValue(int64(tm.Year())))
		tbl.RawSetStr(s, s.intern.Intern("month"), IntValue(int64(tm.Month())))
		tbl.RawSetStr(s, s.intern.Intern("day"), IntValue(int64(tm.Day())))
		tbl.RawSetStr(s, s.intern.Intern("hour"), IntValue(int64(tm.Hour())))
		tbl.RawSetStr(s, s.intern.Intern("min"), IntValue(int64(tm.Minute())))
		tbl.RawSetStr(s, s.intern.Intern("sec"), IntValue(int64(tm.Second())))
		tbl.RawSetStr(s, s.intern.Intern("wday"), IntValue(int64(tm.Weekday())+1))
		tbl.RawSetStr(s, s.intern.Intern("yday"), IntValue(int64(tm.YearDay())))
		tbl.RawSetStr(s, s.intern.Intern("isdst"), BoolValue(tm.IsDST()))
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
	cancelFn := s.nativeCancelFunc()
	var steps int64
	for i := 0; i < len(fmtStr); i++ {
		steps++
		if cancelFn != nil && (steps&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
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
			y2 := ((tm.Year() % 100) + 100) % 100
			err = writeStr(fmt.Sprintf("%02d", y2))
		case 'C':
			y := tm.Year()
			c := y / 100
			if y < 0 && y%100 != 0 {
				c--
			}
			err = writeStr(fmt.Sprintf("%02d", c))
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
			g2 := ((isoY % 100) + 100) % 100
			err = writeStr(fmt.Sprintf("%02d", g2))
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
	ls, err := s.TryIntern(sb.String())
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
	if nul := strings.IndexByte(key, 0); nul >= 0 {
		key = key[:nul]
	}
	v, ok := os.LookupEnv(key)
	if !ok {
		return []Value{NilValue()}, nil
	}
	ls, err := s.TryIntern(v)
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
	if nul := strings.IndexByte(fname, 0); nul >= 0 {
		fname = fname[:nul]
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
	if nul := strings.IndexByte(oldName, 0); nul >= 0 {
		oldName = oldName[:nul]
	}
	newName, err := s.checkStringArg(args, 1, "rename")
	if err != nil {
		return nil, err
	}
	if nul := strings.IndexByte(newName, 0); nul >= 0 {
		newName = newName[:nul]
	}
	if err := os.Rename(oldName, newName); err != nil {
		return ioFail(s, err)
	}
	return []Value{TrueValue()}, nil
}

func nativeOSTmpName(s *State, _ []Value) ([]Value, error) {
	f, err := os.CreateTemp("", "moelua_name_*")
	if err != nil {
		return nil, fmt.Errorf("unable to generate a unique filename")
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return nil, fmt.Errorf("unable to generate a unique filename")
	}
	// On POSIX systems, Lua 5.5's os.tmpname (mkstemp + close) keeps the created
	// file present to reserve the pathname until the caller removes it.
	if runtime.GOOS == "windows" {
		_ = os.Remove(name)
	}
	ls, err := s.TryIntern(name)
	if err != nil {
		_ = os.Remove(name)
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
		if nul := strings.IndexByte(loc, 0); nul >= 0 {
			loc = loc[:nul]
		}
	}
	if len(args) >= 2 && !args[1].IsNil() {
		if !args[1].IsString() && !args[1].IsNumber() {
			return nil, fmt.Errorf("bad argument #2 to 'setlocale' (string expected, got %s)", s.objTypeName(args[1]))
		}
		cat := s.FormatValue(args[1])
		if nul := strings.IndexByte(cat, 0); nul >= 0 {
			cat = cat[:nul]
		}
		switch cat {
		case "all", "collate", "ctype", "monetary", "numeric", "time":
		default:
			return nil, fmt.Errorf("bad argument #2 to 'setlocale' (invalid option '%s')", cat)
		}
	}
	if hasLoc {
		if loc == "C" || loc == "" || loc == "POSIX" {
			return []Value{StringValue(s.intern.Intern("C"))}, nil
		}
		return []Value{NilValue()}, nil
	}
	return []Value{StringValue(s.intern.Intern("C"))}, nil
}

func nativeOSExecute(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{TrueValue()}, nil
	}
	if !args[0].IsString() && !args[0].IsNumber() {
		return nil, fmt.Errorf("bad argument #1 to 'os.execute' (string expected, got %s)", s.objTypeName(args[0]))
	}
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		if cerr := cancelFn(); cerr != nil {
			return nil, cerr
		}
	}
	cmdStr := s.FormatValue(args[0])
	if nul := strings.IndexByte(cmdStr, 0); nul >= 0 {
		cmdStr = cmdStr[:nul]
	}
	s.flushOpenFiles()
	cmd := shellCommand(s.ctx, cmdStr)
	s.inheritedStdStreams(cmd)
	s.childExecDepth.Add(1)
	defer s.childExecDepth.Add(-1)
	err := cmd.Run()
	if s.ctx != nil {
		if cerr := s.ctx.Err(); cerr != nil {
			s.abortErr = cerr
			return nil, cerr
		}
	}
	return execResult(s, err), nil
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
			i, ok, nonInt, err := s.coerceIntKind(a)
			if err != nil {
				return nil, err
			}
			if ok {
				code = int(i)
			} else if nonInt {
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
	key := s.intern.Intern(name)
	v := pkg.RawGetStr(s, key)
	if v.IsNil() && pkg.hasMeta() {
		return s.finishGet(TableValue(pkg), StringValue(key))
	}
	return v, nil
}

func (s *State) registryField(name string) (Value, error) {
	reg := s.registry()
	key := s.intern.Intern(name)
	v := reg.RawGetStr(s, key)
	if v.IsNil() && reg.hasMeta() {
		return s.finishGet(TableValue(reg), StringValue(key))
	}
	return v, nil
}

func (s *State) tableGetStrAny(obj Value, key *LuaString) (Value, error) {
	if obj.IsTable() {
		t := s.asTable(obj)
		if err := s.ensureLookupStrKeyHash(t, key); err != nil {
			return NilValue(), err
		}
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
		name = key.Str()
	} else {
		name = s.FormatValue(args[0])
		key, err = s.TryIntern(name)
		if err != nil {
			return nil, err
		}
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
		msg, jerr := s.joinStringsWithCancel("no field package.preload['", name, "']")
		if jerr != nil {
			return nil, jerr
		}
		ls, err := s.TryIntern(msg)
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(ls)}, nil
	}
	return []Value{v, StringValue(s.intern.Intern(":preload:"))}, nil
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
		ls, ierr := s.TryIntern(errmsg)
		if ierr != nil {
			return nil, ierr
		}
		return []Value{StringValue(ls)}, nil
	}
	fnameLS, ierr := s.TryIntern(fname)
	if ierr != nil {
		return nil, ierr
	}
	mark := s.PinTempMark()
	s.PinTemp(StringValue(fnameLS))
	defer s.UnpinTemp(mark)
	res, err := nativeLoadFile(s, []Value{StringValue(fnameLS)})
	if err != nil {
		return nil, err
	}
	if res[0].IsNil() {
		msg, jerr := s.joinStringsWithCancel("error loading module '", name, "' from file '", fname, "':\n\t", s.FormatValue(res[1]))
		if jerr != nil {
			return nil, jerr
		}
		return nil, errors.New(msg)
	}
	return []Value{res[0], StringValue(fnameLS)}, nil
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
		msg, jerr := s.joinStringsWithCancel("error loading module '", name, "' from file '", fname, "':\n\tdynamic libraries not enabled; check your Lua installation")
		if jerr != nil {
			return nil, jerr
		}
		return nil, errors.New(msg)
	}
	ls, ierr := s.TryIntern(errmsg)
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
		msg, jerr := s.joinStringsWithCancel("error loading module '", name, "' from file '", fname, "':\n\tdynamic libraries not enabled; check your Lua installation")
		if jerr != nil {
			return nil, jerr
		}
		return nil, errors.New(msg)
	}
	ls, ierr := s.TryIntern(errmsg)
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
		name = key.Str()
	} else {
		name = s.FormatValue(args[0])
		key, err = s.TryIntern(name)
		if err != nil {
			return nil, err
		}
	}
	loadedVal, err := s.registryField("_LOADED")
	if err != nil {
		return nil, err
	}
	// Root _LOADED (and later searchers / loader / extra / result) on the active thread
	// stack across all Lua callbacks so GC cannot prematurely finalize them while require runs.
	th := s.cur()
	savedTop := th.top
	baseTop := savedTop
	frames := th.framesSlice(s.arena)
	for fi := range th.nframe {
		cf := &frames[fi]
		if cl := s.frameClosure(cf); cl != nil {
			if end := cf.base + int(s.boundProtoOf(cl).proto.MaxStackSize); end > baseTop {
				baseTop = end
			}
		}
	}
	if err := s.ensureStackWithRoots(th, baseTop+5, loadedVal, []Value{StringValue(key)}); err != nil {
		return nil, err
	}
	stSlice := th.stackSlice(s.arena)
	stSlice[baseTop] = loadedVal
	stSlice[baseTop+1] = NilValue()
	stSlice[baseTop+2] = NilValue()
	stSlice[baseTop+3] = StringValue(key)
	th.top = baseTop + 4
	defer func() {
		stSlice := th.stackSlice(s.arena)
		stSlice[baseTop] = NilValue()
		stSlice[baseTop+1] = NilValue()
		stSlice[baseTop+2] = NilValue()
		stSlice[baseTop+3] = NilValue()
		th.top = savedTop
	}()
	existing, err := s.tableGetStrAny(loadedVal, key)
	if err != nil {
		return nil, err
	}
	if !existing.IsFalsy() {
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
	cancelFn := s.nativeCancelFunc()
	var errs strings.Builder
	var trackedErrBuf int64
	defer func() {
		if trackedErrBuf > 0 {
			s.tempBytes -= trackedErrBuf
		}
	}()
	syncErrBuf := func() {
		if s.memLimit > 0 {
			if cur := int64(errs.Len()); cur > trackedErrBuf {
				s.tempBytes += cur - trackedErrBuf
				trackedErrBuf = cur
			}
		}
	}
	errWork := 0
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
		if cerr := writeStringWithCancel(&errs, name, cancelFn, &errWork); cerr != nil {
			return cerr
		}
		errs.WriteString("' not found:")
		hasErrPrefix = true
		syncErrBuf()
		return nil
	}
	var loader, extra Value
	for i := int64(1); ; i++ {
		if cancelFn != nil && i > 1 && (i&63) == 0 {
			if cerr := cancelFn(); cerr != nil {
				return nil, cerr
			}
		}
		searcher := st.RawGetInt(s, i)
		if searcher.IsNil() {
			if cerr := ensureErrPrefix(); cerr != nil {
				return nil, cerr
			}
			return nil, errors.New(errs.String())
		}
		syncErrBuf()
		res, err := s.Call(searcher, StringValue(key))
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
			if cerr := ensureErrPrefix(); cerr != nil {
				return nil, cerr
			}
			smsg := s.FormatValue(res[0])
			if s.memLimit > 0 {
				if merr := s.checkMem(int64(errs.Len()) + int64(len(smsg)) - trackedErrBuf + 64); merr != nil {
					return nil, merr
				}
			}
			errs.WriteString("\n\t")
			if cerr := writeStringWithCancel(&errs, smsg, cancelFn, &errWork); cerr != nil {
				return nil, cerr
			}
			syncErrBuf()
		}
	}
	if trackedErrBuf > 0 {
		s.tempBytes -= trackedErrBuf
		trackedErrBuf = 0
	}
	errs.Reset()
	stSlice = th.stackSlice(s.arena)
	stSlice[baseTop+1] = loader
	stSlice[baseTop+2] = extra
	res, err := s.Call(loader, StringValue(key), extra)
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
	return []Value{finalVal, extra}, nil
}

func (s *State) checkedReplaceSize(src, oldStr, newStr string) (int64, error) {
	baseLen := int64(len(src))
	if oldStr == "" {
		return baseLen, nil
	}
	cnt, err := countStringWithCancel(src, oldStr, s.nativeCancelFunc())
	if err != nil {
		return 0, err
	}
	if cnt == 0 {
		return baseLen, nil
	}
	diff := int64(len(newStr)) - int64(len(oldStr))
	if diff > 0 && cnt > (math.MaxInt64-baseLen)/diff {
		return 0, luastdlib.ErrStringTooLarge
	}
	outLen := baseLen + cnt*diff
	if outLen >= int64(math.MaxInt)-int64(luaStringHeaderSize) {
		return 0, luastdlib.ErrStringTooLarge
	}
	if s.memLimit > 0 {
		if err := s.checkMem(outLen + 48); err != nil {
			return 0, err
		}
	}
	return outLen, nil
}

// forEachSearchCandidate streams ';' -delimited candidates after replacing '?' with name
// (matching PUC-Rio loadlib.c:488-495: '?' expansion happens BEFORE ';' splitting), while
// enforcing memLimit and cooperative cancellation without materializing quadratic expansions.
func (s *State) forEachSearchCandidate(path, name string, cancelFn func() error, fn func(cand string) (bool, error)) error {
	var steps int64
	hasSemi, err := containsByteWithCancel(name, ';', cancelFn)
	if err != nil {
		return err
	}
	if !hasSemi {
		for tmpl := range strings.SplitSeq(path, ";") {
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if err := cancelFn(); err != nil {
					return err
				}
			}
			if _, err := s.checkedReplaceSize(tmpl, "?", name); err != nil {
				return err
			}
			cand, err := replaceAllWithCancel(tmpl, "?", name, cancelFn)
			if err != nil {
				return err
			}
			stop, err := fn(cand)
			if err != nil || stop {
				return err
			}
		}
		return nil
	}
	var cur strings.Builder
	var stopped bool
	copyWork := 0
	emitPiece := func(piece string) error {
		for len(piece) > 0 {
			semi := strings.IndexByte(piece, ';')
			if semi < 0 {
				if s.memLimit > 0 {
					if err := s.checkMem(int64(cur.Len()) + int64(len(piece)) + 48); err != nil {
						return err
					}
				}
				return writeStringWithCancel(&cur, piece, cancelFn, &copyWork)
			}
			if semi > 0 {
				if s.memLimit > 0 {
					if err := s.checkMem(int64(cur.Len()) + int64(semi) + 48); err != nil {
						return err
					}
				}
				if err := writeStringWithCancel(&cur, piece[:semi], cancelFn, &copyWork); err != nil {
					return err
				}
			}
			steps++
			if cancelFn != nil && (steps&1023) == 0 {
				if err := cancelFn(); err != nil {
					return err
				}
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
	cancelFn := s.nativeCancelFunc()
	if sep != "" {
		if _, err := s.checkedReplaceSize(name, sep, rep); err != nil {
			return "", "", err
		}
		var err error
		name, err = replaceAllWithCancel(name, sep, rep, cancelFn)
		if err != nil {
			return "", "", err
		}
	}
	var errBuf strings.Builder
	var found string
	errWork := 0
	idx := 0
	err := s.forEachSearchCandidate(path, name, cancelFn, func(cand string) (bool, error) {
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
		if cerr := writeStringWithCancel(&errBuf, cand, cancelFn, &errWork); cerr != nil {
			return false, cerr
		}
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
		ls, ierr := s.TryIntern(errmsg)
		if ierr != nil {
			return nil, ierr
		}
		return []Value{NilValue(), StringValue(ls)}, nil
	}
	ls, ierr := s.TryIntern(fname)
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
	return []Value{
		NilValue(),
		StringValue(s.intern.Intern("dynamic libraries not enabled; check your Lua installation")),
		StringValue(s.intern.Intern("absent")),
	}, nil
}

// AddFS registers a Lua package.searchers loader backed by fsys (e.g. embed.FS or os.DirFS).
// Multiple AddFS calls are searched in registration order, right after package.preload and before
// OS filesystem searchers. Module paths honor package.path templates (with leading "./" stripped)
// and reject invalid io/fs paths (such as ".." traversal or absolute paths).
func (s *State) AddFS(fsys fs.FS) {
	pkg := s.pkgTbl()
	if fsys == nil || pkg == nil {
		return
	}
	sv := pkg.RawGetStr(s, s.intern.Intern("searchers"))
	if !sv.IsTable() {
		return
	}
	st := s.asTable(sv)
	searcher, err := s.TryAllocNative(&NativeFunc{
		Name:        "searcher_fs",
		Collectable: true,
		Fn: func(s *State, args []Value) ([]Value, error) {
			return searchFSModule(s, fsys, args)
		},
	})
	if err != nil {
		_ = s.ConsumeMemErr()
		return
	}
	var pinID int
	if s.memLimit > 0 {
		pinID = s.Ref(searcher)
		defer s.Unref(pinID)
	}
	n := st.Len(s)
	pos := min(int64(2+s.fsSearchers), n+1)
	if pos < 1 {
		pos = 1
	}
	// Grow slot n+1 first; if allocation fails under memLimit, abort before overwriting any
	// existing searcher slot and consume the deferred memExceeded flag cleanly.
	if pos <= n {
		st.RawSetInt(s, n+1, st.RawGetInt(s, n))
		if err := s.ConsumeMemErr(); err != nil {
			return
		}
		for i := n - 1; i >= pos; i-- {
			st.RawSetInt(s, i+1, st.RawGetInt(s, i))
			if err := s.ConsumeMemErr(); err != nil {
				return
			}
		}
	}
	st.RawSetInt(s, pos, searcher)
	if err := s.ConsumeMemErr(); err != nil {
		return
	}
	s.fsSearchers++
}

// AddSearcher appends a custom module searcher function to package.searchers.
func (s *State) AddSearcher(fn *NativeFunc) {
	pkg := s.pkgTbl()
	if fn == nil || pkg == nil {
		return
	}
	sv := pkg.RawGetStr(s, s.intern.Intern("searchers"))
	if !sv.IsTable() {
		return
	}
	st := s.asTable(sv)
	v := s.NativeValue(fn)
	if s.memLimit > 0 {
		id := s.Ref(v)
		defer s.Unref(id)
	}
	st.RawSetInt(s, st.Len(s)+1, v)
	_ = s.ConsumeMemErr()
}

func searchFSModule(s *State, fsys fs.FS, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bad argument #1 to 'searcher_fs' (string expected)")
	}
	name := s.FormatValue(args[0])
	pathStr := defaultLuaPath
	if pkg := s.pkgTbl(); pkg != nil {
		if pv := pkg.RawGetStr(s, s.intern.Intern("path")); pv.IsString() {
			pathStr = s.asString(pv).Str()
		}
	}
	cancelFn := s.nativeCancelFunc()
	if _, err := s.checkedReplaceSize(name, ".", "/"); err != nil {
		return nil, err
	}
	rel, err := replaceAllWithCancel(name, ".", "/", cancelFn)
	if err != nil {
		return nil, err
	}
	var tried strings.Builder
	var triedCount int
	triedWork := 0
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
		if cerr := writeStringWithCancel(&tried, cand, cancelFn, &triedWork); cerr != nil {
			return cerr
		}
		tried.WriteString(suffix)
		triedCount++
		return nil
	}
	var loadedRes []Value
	err = s.forEachSearchCandidate(pathStr, rel, cancelFn, func(rawCand string) (bool, error) {
		if rawCand == "" {
			return false, nil
		}
		cand, cerr := replaceAllWithCancel(rawCand, "\\", "/", cancelFn)
		if cerr != nil {
			return false, cerr
		}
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
			msg, jerr := s.joinStringsWithCancel("error reading module '", name, "' from file '", cand, "': ", err.Error())
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		if fi, serr := f.Stat(); serr == nil && fi.IsDir() {
			_ = f.Close()
			msg, jerr := s.joinStringsWithCancel("error reading module '", name, "' from file '", cand, "': is a directory")
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		fn, err := s.LoadChunkReader(fileErrReader{r: f}, "@"+cand)
		_ = f.Close()
		if err != nil {
			if errors.Is(err, errCoroCloseSelf) || isUncatchableErr(err) {
				return false, err
			}
			var fre loadFileReadErr
			if errors.As(err, &fre) {
				msg, jerr := s.joinStringsWithCancel("error reading module '", name, "' from file '", cand, "': ", fre.err.Error())
				if jerr != nil {
					return false, jerr
				}
				return false, errors.New(msg)
			}
			if strings.Contains(err.Error(), "not enough memory") {
				return false, err
			}
			msg, jerr := s.joinStringsWithCancel("error loading module '", name, "' from file '", cand, "':\n\t", err.Error())
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		mark := s.PinTempMark()
		s.PinTemp(fn)
		candStr, ierr := s.TryIntern(cand)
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
		return []Value{StringValue(s.intern.Intern("no file in fs.FS"))}, nil
	}
	ls, ierr := s.TryIntern(tried.String())
	if ierr != nil {
		return nil, ierr
	}
	return []Value{StringValue(ls)}, nil
}
