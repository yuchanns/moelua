package vm

import (
	"bufio"
	"bytes"
	"context"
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
	if s.memCtrl {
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

// Warning emits a Lua warning fragment (matching PUC-Rio lua_warning / lauxlib.c warnf).
// When a custom WarnHook is installed via SetWarnHook, it receives every (msg, toCont) directly.
// Otherwise the default handler implements PUC-Rio's @on / @off / @* control messages and
// streams "Lua warning: <parts>\n" directly to errOutput() without buffering.
func (s *State) Warning(msg string, toCont bool) {
	_ = s.warningStream(msg, toCont, false, nil, nil)
}

func (s *State) warningStream(msg string, toCont, cloneForHook bool, cancelFn func() error, work *int) error {
	if s.ext != nil && s.ext.warnHook != nil {
		if cloneForHook {
			msg = strings.Clone(msg)
		}
		s.ext.warnHook(msg, toCont)
		return nil
	}
	if !s.warnCont {
		if !toCont && len(msg) > 0 && msg[0] == '@' {
			switch msg {
			case "@on":
				s.warnOn = true
			case "@off":
				s.warnOn = false
			}
			return nil
		}
		if !s.warnOn {
			return nil
		}
		if w := s.errOutput(); w != nil {
			_, _ = io.WriteString(w, "Lua warning: ")
		}
	}
	if !s.warnOn {
		return nil
	}
	if w := s.errOutput(); w != nil {
		if cancelFn != nil && work != nil {
			if err := writeIOStringWithCancel(w, msg, cancelFn, work); err != nil {
				s.warnCont = toCont
				return err
			}
		} else {
			_, _ = io.WriteString(w, msg)
		}
		if !toCont {
			_, _ = io.WriteString(w, "\n")
		}
	}
	s.warnCont = toCont
	return nil
}

func (s *State) emitWarning(msg string) {
	s.Warning(msg, false)
}

func (s *State) emitWarningParts(parts ...string) error {
	if len(parts) == 0 {
		return nil
	}
	hasHook := s.ext != nil && s.ext.warnHook != nil
	if !hasHook && (!s.warnOn || s.errOutput() == nil) {
		return nil
	}
	cancelFn := s.nativeCancelFunc()
	work := 0
	for i, p := range parts {
		if err := s.warningStream(p, i < len(parts)-1, true, cancelFn, &work); err != nil {
			return err
		}
	}
	return nil
}

func nativeWarn(s *State, args []Value) ([]Value, error) {
	if _, err := s.CheckString(args, 1); err != nil {
		return nil, err
	}
	for i := 2; i <= len(args); i++ {
		if _, err := s.CheckString(args, i); err != nil {
			return nil, err
		}
	}
	cancelFn := s.nativeCancelFunc()
	work := 0
	last := len(args) - 1
	for i, a := range args {
		var str string
		var fromArena bool
		if a.IsString() {
			str = s.strOf(a)
			fromArena = true
		} else {
			str = s.FormatValue(a)
		}
		if err := s.warningStream(str, i < last, fromArena, cancelFn, &work); err != nil {
			return nil, err
		}
	}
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

// fileErrBufReader wraps an existing *bufio.Reader without adding a second buffer
// (implementing both io.Reader and io.ByteReader for compiler/undumper streaming)
// so any mid-stream file/stdin read failure is classified as loadFileReadErr.
type fileErrBufReader struct {
	br *bufio.Reader
}

func (f fileErrBufReader) Read(p []byte) (int, error) {
	n, err := f.br.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, loadFileReadErr{err: err}
	}
	return n, err
}

func (f fileErrBufReader) ReadByte() (byte, error) {
	b, err := f.br.ReadByte()
	if err != nil && !errors.Is(err, io.EOF) {
		return b, loadFileReadErr{err: err}
	}
	return b, err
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
		return 0, r.s.handleProtectedParserErr(r.s.auxError("reader function must return a string"))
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

func (s *State) undumpBytes(data []byte, chunkName string) (*bytecode.Proto, error) {
	cancelFn := s.nativeCancelFunc()
	var checkMem func(int64) error
	if s.memCtrl {
		checkMem = func(n int64) error {
			return s.checkMem(n)
		}
	}
	return bytecode.UndumpWithName(data, chunkName, checkMem, cancelFn)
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

// parserNestingLimiter shares State's LUAI_MAXCCALLS budget with compiler.Compile /
// compiler.CompileReader (matching PUC-Rio lparser.c:570 enterlevel -> luaE_incCstack).
type parserNestingLimiter struct {
	s  *State
	th *Thread
}

func (p parserNestingLimiter) Enter() error {
	p.s.nesting++
	cframes := 0
	if p.th != nil {
		cframes = int(p.th.cCallFrames)
	}
	if err := p.s.checkNesting(p.s.nesting + cframes); err != nil {
		return p.s.handleProtectedParserErr(err)
	}
	return nil
}

func (p parserNestingLimiter) Leave() {
	if p.s.nesting > 0 {
		p.s.nesting--
	}
}

// handleProtectedParserErr mirrors PUC-Rio ldo.c:1183 (luaD_protectedparser using
// luaD_pcall(..., L->errfunc)): runtime errors raised inside the parser or generic
// reader (e.g. C stack overflow, non-string reader return) invoke any enclosing
// message handler while the load() C frame is still on the stack.
func (s *State) handleProtectedParserErr(err error) error {
	if err == nil || isUncatchableErr(err) || errors.Is(err, errCoroCloseSelf) {
		return err
	}
	kind := errKindOf(err)
	if kind != ErrRun {
		return err
	}
	th := s.cur()
	if th == nil {
		return err
	}
	if outerCatch := s.outerXPCatchIdx(th, th.nframe); outerCatch >= 0 {
		frames := th.framesSlice(s.arena)
		rawVal := errorToLuaValue(s, err)
		hv, hk, uerr := s.callXPCallHandler(th, outerCatch, frames[outerCatch].errFunc, rawVal)
		if uerr != nil {
			s.abortErr = uerr
			return uerr
		}
		return &LuaError{Val: hv, Kind: hk, xpHandled: true}
	}
	if _, ok := err.(*LuaError); !ok {
		return &LuaError{Val: errorToLuaValue(s, err), Kind: ErrRun}
	}
	return err
}

func (s *State) loadChunkString(src, chunkName, mode string, env Value, hasEnv, stripFileHeader bool) (Value, error) {
	chunkName = CutAtNUL(chunkName)
	mode = CutAtNUL(mode)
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
		p, err := s.undumpBytes(unsafe.Slice(unsafe.StringData(src), len(src)), chunkName)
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
	allowText, cerr := containsByteWithCancel(mode, 't', cancelFn)
	if cerr != nil {
		return NilValue(), cerr
	}
	if !allowText {
		return NilValue(), fmt.Errorf("attempt to load a text chunk (mode is '%s')", mode)
	}
	compFn := s.compileFunc()
	if compFn == nil {
		return NilValue(), fmt.Errorf("text compiler not configured")
	}
	var p *bytecode.Proto
	var err error
	if s.compileReaderFunc() != nil {
		// Default compiler: preserve string fast path while honoring memCtrl, execution controls,
		// shared LUAI_MAXCCALLS nesting budget, and exact Lua 5.5 file-header stripping policy.
		savedNesting := s.nesting
		defer func() { s.nesting = savedNesting }()
		opts := []compiler.Option{
			compiler.SkipFileHeader(stripFileHeader),
			compiler.WithNestingLimiter(parserNestingLimiter{s: s, th: s.cur()}),
		}
		if s.memCtrl {
			opts = append(opts, compiler.WithMemoryCheck(func(n int64) error {
				return s.checkMem(n)
			}))
		}
		if cancelFn != nil {
			opts = append(opts, compiler.WithCancel(cancelFn))
		}
		p, err = compiler.Compile(chunkName, src, opts...)
	} else {
		p, err = compFn(chunkName, src)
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
	chunkName = CutAtNUL(chunkName)
	mode = CutAtNUL(mode)
	isBin := len(data) > 0 && data[0] == 0x1b
	if isBin {
		allowBin, cerr := containsByteWithCancel(mode, 'b', s.nativeCancelFunc())
		if cerr != nil {
			return NilValue(), cerr
		}
		if !allowBin {
			return NilValue(), fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode)
		}
		p, err := s.undumpBytes(data, chunkName)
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
	return s.loadChunkString(string(data), chunkName, mode, env, hasEnv, false)
}

func (s *State) loadChunkReader(r io.Reader, chunkName, mode string, env Value, hasEnv, stripFileHeader bool) (Value, error) {
	chunkName = CutAtNUL(chunkName)
	mode = CutAtNUL(mode)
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
						break
					}
					return NilValue(), loadFileReadErr{err: rerr}
				}
			}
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
	var src io.Reader = br
	if stripFileHeader {
		src = fileErrBufReader{br: br}
	}
	tm := s.beginTempMem()
	defer tm.release()
	checkMem := tm.limitFunc(0)
	cancelFn := s.nativeCancelFunc()
	if isBin {
		allowBin, cerr := containsByteWithCancel(mode, 'b', cancelFn)
		if cerr != nil {
			return NilValue(), cerr
		}
		if !allowBin {
			return NilValue(), fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode)
		}
		p, uerr := bytecode.UndumpReaderWithName(src, chunkName, checkMem, cancelFn)
		if uerr != nil {
			return NilValue(), uerr
		}
		tm.release()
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
	compFn := s.compileFunc()
	if compFn == nil {
		return NilValue(), fmt.Errorf("text compiler not configured")
	}
	var p *bytecode.Proto
	if compReaderFn := s.compileReaderFunc(); compReaderFn != nil {
		savedNesting := s.nesting
		defer func() { s.nesting = savedNesting }()
		opts := []compiler.Option{
			compiler.SkipFileHeader(false),
			compiler.WithNestingLimiter(parserNestingLimiter{s: s, th: s.cur()}),
		}
		if checkMem != nil {
			opts = append(opts, compiler.WithMemoryCheck(checkMem))
		}
		if cancelFn != nil {
			opts = append(opts, compiler.WithCancel(cancelFn))
		}
		p, err = compReaderFn(chunkName, src, opts...)
		if err != nil {
			return NilValue(), err
		}
	} else {
		// Custom host compiler registered via SetCompiler: read bounded stream and delegate.
		data, rerr := s.readBoundedStream(src)
		if rerr != nil {
			return NilValue(), rerr
		}
		p, err = compFn(chunkName, string(data))
		if err != nil {
			return NilValue(), err
		}
	}
	tm.release()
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
	tm := s.beginTempMem()
	defer tm.release()
	cancelFn := s.nativeCancelFunc()
	var tmp [4096]byte
	for {
		n, err := r.Read(tmp[:])
		reads++
		if n > 0 {
			if merr := tm.reserve(readBytes+int64(n), 0); merr != nil {
				return nil, merr
			}
			prevStride := readBytes / 4096
			buf.Write(tmp[:n])
			readBytes += int64(n)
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
	// Exact Lua 5.5 lbaselib.c:luaB_load order:
	// 1) probe arg #1 as string/number (no error yet), 2) check mode (#3),
	// 3) check chunkname (#2), 4) if not string/number, checktype(#1, function).
	isStr := len(args) > 0 && (args[0].IsString() || args[0].IsNumber())
	mode, err := s.OptString(args, 3, "bt")
	if err != nil {
		return nil, err
	}
	mode = CutAtNUL(mode)
	// Lua 5.5 rejects fixed-buffer mode 'B' from Lua scripts (lbaselib.c:342-349).
	hasB, cerr := containsByteWithCancel(mode, 'B', s.nativeCancelFunc())
	if cerr != nil {
		return nil, cerr
	}
	if err := s.ArgCheck(!hasB, 3, "invalid mode"); err != nil {
		return nil, err
	}
	var strSrc string
	var chunkName string
	if isStr {
		strSrc = s.FormatValue(args[0])
		chunkName, err = s.OptString(args, 2, strSrc)
		if err != nil {
			return nil, err
		}
	} else {
		chunkName, err = s.OptString(args, 2, "=(load)")
		if err != nil {
			return nil, err
		}
		if err := s.CheckType(args, 1, TypeFunction); err != nil {
			return nil, err
		}
	}
	hasEnv := len(args) >= 4
	env := NilValue()
	if hasEnv {
		env = args[3]
	}
	var fn Value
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

// CompileString compiles Lua 5.5.1 source text into a verified *bytecode.Proto while
// honoring the State's memory limit, cancellation context, and instruction budget.
func (s *State) CompileString(name, src string) (*bytecode.Proto, error) {
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	tm := s.beginTempMem()
	defer tm.release()
	var opts []compiler.Option
	if f := tm.limitFunc(0); f != nil {
		opts = append(opts, compiler.WithMemoryCheck(f))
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
	tm := s.beginTempMem()
	defer tm.release()
	var opts []compiler.Option
	if f := tm.limitFunc(0); f != nil {
		opts = append(opts, compiler.WithMemoryCheck(f))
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

func nativeLoadFile(s *State, args []Value) ([]Value, error) {
	var fname string
	hasFile := len(args) > 0 && !args[0].IsNil()
	if hasFile {
		var err error
		fname, err = s.CheckString(args, 1)
		if err != nil {
			return nil, err
		}
		fname = CutAtNUL(fname)
	}
	mode, err := s.OptString(args, 2, "bt")
	if err != nil {
		return nil, err
	}
	mode = CutAtNUL(mode)
	hasB, cerr := containsByteWithCancel(mode, 'B', s.nativeCancelFunc())
	if cerr != nil {
		return nil, cerr
	}
	if err := s.ArgCheck(!hasB, 2, "invalid mode"); err != nil {
		return nil, err
	}
	chunkName := "=stdin"
	var r io.Reader
	var f *os.File
	if !hasFile {
		// Pass io.stdin's *bufio.Reader directly so loadChunkReader reuses its buffer without
		// creating a second read-ahead buffer that would consume bytes past the chunk.
		r = s.StdinReader()
	} else {
		chunkName = "@" + fname
		f, err = os.Open(fname)
		if err != nil {
			reason, _ := formatOSReason(err)
			return []Value{NilValue(), s.internErrStr("cannot open " + fname + ": " + reason)}, nil
		}
		defer f.Close()
		r = f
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
			if hasFile {
				target = fname
			}
			// lauxlib.c:853 clears errno before fclose; read failure reports "cannot read <name>".
			return []Value{NilValue(), s.internErrStr("cannot read " + target)}, nil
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
	reg := s.registry()
	var fileMT *Table
	createdMT := false
	if existing := reg.RawGetGoString(s, "FILE*"); existing.IsTable() {
		fileMT = s.asTable(existing)
	} else {
		fileMT = s.newLibTable(0, 12)
		if fileMT == nil {
			return nil
		}
		createdMT = true
	}
	pinMT := s.pinRuntime(TableValue(fileMT))
	defer s.unpinRuntime(pinMT)

	fileMethods := s.newLibTable(0, 10)
	if fileMethods == nil {
		return nil
	}
	pinMethods := s.pinRuntime(TableValue(fileMethods))
	defer s.unpinRuntime(pinMethods)

	s.registerStdFunc(fileMethods, stdBuiltinFileRead)
	s.registerStdFunc(fileMethods, stdBuiltinFileWrite)
	s.registerStdFunc(fileMethods, stdBuiltinFileClose)
	s.registerStdFunc(fileMethods, stdBuiltinFileFlush)
	s.registerStdFunc(fileMethods, stdBuiltinFileSeek)
	s.registerStdFunc(fileMethods, stdBuiltinFileLines)
	s.registerStdFunc(fileMethods, stdBuiltinFileSetvbuf)
	if s.memExceeded {
		return nil
	}

	fileMT.RawSetStr(s, s.intern.tm(TMIndex), TableValue(fileMethods))
	if s.memExceeded {
		return nil
	}
	fileMT.RawSetStr(s, s.intern.Intern("__name"), StringValue(s.intern.Intern("FILE*")))
	s.registerStdFunc(fileMT, stdBuiltinFileToString)
	s.registerStdFunc(fileMT, stdBuiltinFileGCClose)
	s.registerStdFunc(fileMT, stdBuiltinFileGC)
	if s.memExceeded {
		return nil
	}
	if createdMT {
		reg.RawSetStr(s, s.intern.Intern("FILE*"), TableValue(fileMT))
		if s.memExceeded {
			return nil
		}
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

	reg.RawSetStr(s, s.intern.Intern("_IO_input"), stdinUD)
	if !s.memExceeded {
		reg.RawSetStr(s, s.intern.Intern("_IO_output"), stdoutUD)
	}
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
	s.registerStdFunc(ioTbl, stdBuiltinIOOpen)
	s.registerStdFunc(ioTbl, stdBuiltinIOClose)
	s.registerStdFunc(ioTbl, stdBuiltinIOInput)
	s.registerStdFunc(ioTbl, stdBuiltinIOOutput)
	s.registerStdFunc(ioTbl, stdBuiltinIORead)
	s.registerStdFunc(ioTbl, stdBuiltinIOWrite)
	s.registerStdFunc(ioTbl, stdBuiltinIOFlush)
	s.registerStdFunc(ioTbl, stdBuiltinIOLines)
	s.registerStdFunc(ioTbl, stdBuiltinIOTmpfile)
	s.registerStdFunc(ioTbl, stdBuiltinIOType)
	s.registerStdFunc(ioTbl, stdBuiltinIOPopen)
	if s.memExceeded {
		s.fileMetaRef = prevFileMeta
		return nil
	}
	s.stdinRef = stdinUD.Ref()
	s.stdoutRef = stdoutUD.Ref()
	s.stderrRef = stderrUD.Ref()
	s.stdinInput = stdinUD
	return ioTbl
}

func (s *State) allocFileUD(lf *luaFile) (Value, error) {
	ref, err := s.collector.Alloc(int(unsafe.Sizeof(Userdata{})), gcKindUserdata)
	if err != nil {
		return NilValue(), s.memError()
	}
	u := arena.AsSmall[Userdata](s.arena, ref)
	u.self = ref
	u.metaRef = s.fileMetaRef
	u.hdr.Flags |= udFlagFile
	u.dataRef = s.goRefs.Alloc(lf)
	if !lf.isStd {
		fi := &fileInner{f: lf.f, w: lf.w, cmd: lf.cmd, removePath: lf.removePath}
		lf.inner = fi
		runtime.AddCleanup(lf, cleanupFileInner, fi)
		ext := s.ensureExt()
		ext.openFiles = append(ext.openFiles, fi)
		if len(ext.openFiles)&63 == 0 {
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
	if s.memCtrl {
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

func (s *State) openFileCount() int {
	if s.ext == nil {
		return 0
	}
	return len(s.ext.openFiles)
}

func (s *State) compactOpenFiles() {
	if s.ext == nil || len(s.ext.openFiles) == 0 {
		return
	}
	kept := s.ext.openFiles[:0]
	for _, fi := range s.ext.openFiles {
		if !fi.isClosed() {
			kept = append(kept, fi)
		}
	}
	clear(s.ext.openFiles[len(kept):])
	s.ext.openFiles = kept
}

func (s *State) flushOpenFiles() {
	if s.ext != nil {
		for i := len(s.ext.openFiles) - 1; i >= 0; i-- {
			_ = s.ext.openFiles[i].flush()
		}
	}
	if reg := s.registry(); reg != nil {
		if lf, ok := s.asLuaFile(reg.RawGetGoString(s, "_IO_output")); ok && !lf.closed {
			_ = lf.flushWriter()
		}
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

func (s *State) closeOpenFilesWithErr() error {
	if s.ext == nil || len(s.ext.openFiles) == 0 {
		return nil
	}
	var firstErr error
	for i := len(s.ext.openFiles) - 1; i >= 0; i-- {
		if err := s.ext.openFiles[i].flushAndClose(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.ext.openFiles = nil
	return firstErr
}

func (s *State) asLuaFile(v Value) (*luaFile, bool) {
	if !v.IsUserdata() {
		return nil, false
	}
	return s.UserdataData[*luaFile](s.asUserdata(v))
}

func (s *State) toFileStream(args []Value, narg int) (*luaFile, error) {
	u, err := s.CheckUserdataRaw(args, narg, "FILE*")
	if err != nil {
		return nil, err
	}
	lf, ok := s.UserdataData[*luaFile](u)
	if !ok {
		return nil, s.TypeErrorVal(narg, argAt(args, narg), "FILE*")
	}
	return lf, nil
}

func (s *State) toOpenFile(args []Value, narg int) (*luaFile, error) {
	lf, err := s.toFileStream(args, narg)
	if err != nil {
		return nil, err
	}
	if lf.closed {
		return nil, s.auxError("attempt to use a closed file")
	}
	return lf, nil
}

func (s *State) getIOFile(regKey, label string) (Value, *luaFile, error) {
	v := s.registry().RawGetGoString(s, regKey)
	lf, ok := s.asLuaFile(v)
	if !ok || lf.closed {
		return NilValue(), nil, s.auxErrorf("default %s file is closed", label)
	}
	return v, lf, nil
}

func (s *State) setIOFile(regKey string, v Value) error {
	k, err := s.TryIntern(regKey)
	if err != nil {
		return err
	}
	s.registry().RawSetStr(s, k, v)
	return s.ConsumeMemErr()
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
	filename, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	filename = CutAtNUL(filename)
	mode, err := s.OptString(args, 2, "r")
	if err != nil {
		return nil, err
	}
	mode = CutAtNUL(mode)
	if err := s.ArgCheck(isValidIOMode(mode), 2, "invalid mode"); err != nil {
		return nil, err
	}
	lf, err := openFileWithMode(filename, mode)
	if err != nil {
		return s.fileResultNamed(false, err, filename)
	}
	ud, err := s.tryNewFileUD(lf)
	if err != nil {
		return nil, err
	}
	return []Value{ud}, nil
}

func nativeIOClose(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		return nativeFileClose(s, []Value{s.registry().RawGetGoString(s, "_IO_output")})
	}
	return nativeFileClose(s, args)
}

func gIOFile(s *State, args []Value, regKey, mode string) ([]Value, error) {
	if len(args) > 0 && !args[0].IsNil() {
		if args[0].IsString() || args[0].IsNumber() {
			fname := CutAtNUL(s.FormatValue(args[0]))
			lf, err := openFileWithMode(fname, mode)
			if err != nil {
				reason, _ := formatOSReason(err)
				return nil, s.auxErrorf("cannot open file '%s' (%s)", fname, reason)
			}
			ud, err := s.tryNewFileUD(lf)
			if err != nil {
				return nil, err
			}
			if err := s.setIOFile(regKey, ud); err != nil {
				return nil, err
			}
			return []Value{ud}, nil
		}
		if _, err := s.toOpenFile(args, 1); err != nil {
			return nil, err
		}
		if err := s.setIOFile(regKey, args[0]); err != nil {
			return nil, err
		}
		return []Value{args[0]}, nil
	}
	return []Value{s.registry().RawGetGoString(s, regKey)}, nil
}

func nativeIOInput(s *State, args []Value) ([]Value, error) {
	return gIOFile(s, args, "_IO_input", "r")
}

func nativeIOOutput(s *State, args []Value) ([]Value, error) {
	return gIOFile(s, args, "_IO_output", "w")
}

func nativeIORead(s *State, args []Value) ([]Value, error) {
	_, lf, err := s.getIOFile("_IO_input", "input")
	if err != nil {
		return nil, err
	}
	return gRead(s, lf, args, 1)
}

func nativeIOWrite(s *State, args []Value) ([]Value, error) {
	fileVal, lf, err := s.getIOFile("_IO_output", "output")
	if err != nil {
		return nil, err
	}
	return gWrite(s, lf, fileVal, args, 1)
}

func nativeIOFlush(s *State, _ []Value) ([]Value, error) {
	_, lf, err := s.getIOFile("_IO_output", "output")
	if err != nil {
		return nil, err
	}
	return s.auxFlush(lf)
}

func nativeIOTmpfile(s *State, _ []Value) ([]Value, error) {
	f, err := os.CreateTemp("", "moelua-tmp-*")
	if err != nil {
		return s.FileResult(false, err, "")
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
	if err := s.CheckAny(args, 1); err != nil {
		return nil, err
	}
	u, ok := s.TestUserdataRaw(args[0], "FILE*")
	if !ok {
		return []Value{NilValue()}, nil
	}
	lf, ok := s.UserdataData[*luaFile](u)
	if !ok {
		return []Value{NilValue()}, nil
	}
	if lf.closed {
		return []Value{StringValue(s.intern.Intern("closed file"))}, nil
	}
	return []Value{StringValue(s.intern.Intern("file"))}, nil
}

func shellCommand(ctx context.Context, cmdStr string) *exec.Cmd {
	// Clone cmdStr so persistent exec.Cmd handles (io.popen) never retain Arena string slices.
	cmdStr = strings.Clone(cmdStr)
	var cmd *exec.Cmd
	if ctx != nil {
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "cmd", "/C", cmdStr)
		} else {
			cmd = exec.CommandContext(ctx, "/bin/sh", "-c", cmdStr)
		}
		configureCancelableCmd(cmd)
		return cmd
	}
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/C", cmdStr)
	}
	return exec.Command("/bin/sh", "-c", cmdStr)
}

func (s *State) inheritedStdStreams(cmd *exec.Cmd) {
	cmd.Stdin = os.Stdin
	if w := s.output(); w != nil {
		cmd.Stdout = w
	} else {
		cmd.Stdout = os.Stdout
	}
	if ew := s.errOutput(); ew != nil {
		cmd.Stderr = ew
	} else {
		cmd.Stderr = os.Stderr
	}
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
	prog, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	prog = CutAtNUL(prog)
	mode, err := s.OptString(args, 2, "r")
	if err != nil {
		return nil, err
	}
	mode = CutAtNUL(mode)
	if err := s.ArgCheck(validPopenMode(mode), 2, "invalid mode"); err != nil {
		return nil, err
	}
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		if cerr := cancelFn(); cerr != nil {
			return nil, cerr
		}
	}
	if s.memCtrl {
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
			return s.fileResultNamed(false, perr, prog)
		}
		cmd.Stdin = pr
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			return s.fileResultNamed(false, err, prog)
		}
		_ = pr.Close()
		f = pw
	} else {
		pr, pw, perr := os.Pipe()
		if perr != nil {
			return s.fileResultNamed(false, perr, prog)
		}
		cmd.Stdout = pw
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			return s.fileResultNamed(false, err, prog)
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
	lf, err := s.toFileStream(args, 1)
	if err != nil {
		return nil, err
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
	lf, err := s.toOpenFile(args, 1)
	if err != nil {
		return nil, err
	}
	if lf.isStd {
		// Per Lua 5.5 liolib.c:io_noclose: returns exactly 2 values (fail, "cannot close standard file").
		return []Value{NilValue(), StringValue(s.intern.Intern("cannot close standard file"))}, nil
	}
	freed := lf.memBytes()
	isPipe := lf.cmd != nil
	err = lf.closeFile()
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
		return s.ExecResult(err)
	}
	return s.FileResult(err == nil, err, "")
}

func nativeFileGCClose(s *State, args []Value) ([]Value, error) {
	lf, err := s.toFileStream(args, 1)
	if err != nil {
		return nil, err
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

func (s *State) auxFlush(lf *luaFile) ([]Value, error) {
	if err := lf.flushWriter(); err != nil {
		return s.FileResult(false, err, "")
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

func nativeFileFlush(s *State, args []Value) ([]Value, error) {
	lf, err := s.toOpenFile(args, 1)
	if err != nil {
		return nil, err
	}
	return s.auxFlush(lf)
}

func tryNewBufioWriter(w io.Writer, size int64) (bw *bufio.Writer, ok bool) {
	if size > int64(math.MaxInt) {
		return nil, false
	}
	defer func() {
		if r := recover(); r != nil {
			if _, isRT := r.(runtime.Error); isRT {
				bw = nil
				ok = false
				return
			}
			panic(r)
		}
	}()
	return bufio.NewWriterSize(w, int(size)), true
}

var setvbufModeNames = []string{"no", "full", "line"}

func nativeFileSetvbuf(s *State, args []Value) ([]Value, error) {
	lf, err := s.toOpenFile(args, 1)
	if err != nil {
		return nil, err
	}
	op, err := s.CheckOption(args, 2, "", setvbufModeNames)
	if err != nil {
		return nil, err
	}
	sz, err := s.OptInt(args, 3, int64(luaLBufferSize))
	if err != nil {
		return nil, err
	}
	if err := lf.flushWriter(); err != nil {
		return s.FileResult(false, err, "")
	}
	oldSz := int64(0)
	if lf.w != nil {
		oldSz = int64(lf.w.Size())
	}
	switch op {
	case 0: // "no"
		lf.bufMode = bufModeNo
		lf.w = nil
		if oldSz > 0 {
			s.subExtraMem(oldSz)
		}
	case 1, 2: // "full", "line"
		if sz < 0 {
			if s.memCtrl {
				return nil, s.memError()
			}
			return s.FileResult(false, syscall.ENOMEM, "")
		}
		effSz := sz
		if effSz == 0 {
			effSz = 4096
		}
		delta := effSz - oldSz
		if delta > 0 && s.memCtrl {
			if err := s.checkMem(delta); err != nil {
				return nil, err
			}
		}
		bw, ok := tryNewBufioWriter(lf.f, effSz)
		if !ok {
			if s.memCtrl {
				return nil, s.memError()
			}
			return s.FileResult(false, syscall.ENOMEM, "")
		}
		if op == 1 {
			lf.bufMode = bufModeFull
		} else {
			lf.bufMode = bufModeLine
		}
		lf.w = bw
		actualSz := int64(bw.Size())
		actualDelta := actualSz - oldSz
		if actualDelta > 0 {
			s.extraMemBytes += actualDelta
			s.collector.AddDebt(actualDelta)
		} else if actualDelta < 0 {
			s.subExtraMem(-actualDelta)
		}
	}
	if lf.inner != nil {
		lf.inner.mu.Lock()
		lf.inner.w = lf.w
		lf.inner.mu.Unlock()
	}
	return []Value{TrueValue()}, nil
}

var seekModeNames = []string{"set", "cur", "end"}
var seekModeVals = [3]int{io.SeekStart, io.SeekCurrent, io.SeekEnd}

func nativeFileSeek(s *State, args []Value) ([]Value, error) {
	lf, err := s.toOpenFile(args, 1)
	if err != nil {
		return nil, err
	}
	op, err := s.CheckOption(args, 2, "cur", seekModeNames)
	if err != nil {
		return nil, err
	}
	offset, err := s.OptInt(args, 3, 0)
	if err != nil {
		return nil, err
	}
	if err := lf.flushWriter(); err != nil {
		return s.FileResult(false, err, "")
	}
	whence := seekModeVals[op]
	seekOffset := offset
	if lf.r != nil && whence == io.SeekCurrent {
		// Adjust underlying file position for buffered reader before seeking.
		seekOffset -= int64(lf.r.Buffered())
	}
	pos, err := lf.f.Seek(seekOffset, whence)
	if err != nil {
		return s.FileResult(false, err, "")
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
		if !s.memCtrl {
			return io.ReadAll(r)
		}
		var buf bytes.Buffer
		tm := s.beginTempMem()
		defer tm.release()
		var tmp [4096]byte
		for {
			n, err := r.Read(tmp[:])
			if n > 0 {
				if merr := tm.reserve(int64(buf.Len()+n), 0); merr != nil {
					return nil, merr
				}
				buf.Write(tmp[:n])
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

// readLineBuf reads one line into a vm.Buffer, honoring memLimit and cooperative cancellation
// (matching liolib.c:read_line).
func readLineBuf(s *State, r *bufio.Reader, keepNL bool) (Value, bool, error) {
	var b Buffer
	b.init(s)
	defer b.Close()
	cancelFn := s.nativeCancelFunc()
	for {
		// Poll only once a line spans multiple fragments so short-line reads are not charged.
		if cancelFn != nil && b.Len() > 0 {
			if cerr := cancelFn(); cerr != nil {
				return NilValue(), false, cerr
			}
		}
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 {
			if _, werr := b.Write(frag); werr != nil {
				return NilValue(), false, werr
			}
		}
		if err == nil {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return NilValue(), false, cerr
				}
			}
			if !keepNL && b.Len() > 0 && b.Bytes()[b.Len()-1] == '\n' {
				b.Sub(1)
			}
			v, rerr := b.Result()
			if rerr != nil {
				return NilValue(), false, rerr
			}
			return v, true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return NilValue(), false, cerr
				}
			}
			if b.Len() == 0 {
				return NilValue(), false, nil
			}
			v, rerr := b.Result()
			if rerr != nil {
				return NilValue(), false, rerr
			}
			return v, true, nil
		}
		if s.ctx != nil {
			if cerr := s.ctx.Err(); cerr != nil {
				s.abortErr = cerr
				return NilValue(), false, cerr
			}
		}
		return NilValue(), false, ioReadErr{err}
	}
}

// readAllBuf reads to EOF incrementally into a vm.Buffer (matching liolib.c:read_all).
func readAllBuf(s *State, r *bufio.Reader) (Value, error) {
	var b Buffer
	b.init(s)
	defer b.Close()
	cancelFn := s.nativeCancelFunc()
	for {
		if cancelFn != nil && b.Len() > 0 {
			if cerr := cancelFn(); cerr != nil {
				return NilValue(), cerr
			}
		}
		dst, perr := b.PrepSize(4096)
		if perr != nil {
			return NilValue(), perr
		}
		n, err := r.Read(dst)
		if n > 0 {
			b.CommitSize(n)
		}
		if errors.Is(err, io.EOF) {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return NilValue(), cerr
				}
			}
			return b.Result()
		}
		if err != nil {
			if s.ctx != nil {
				if cerr := s.ctx.Err(); cerr != nil {
					s.abortErr = cerr
					return NilValue(), cerr
				}
			}
			return NilValue(), ioReadErr{err}
		}
	}
}

// readCharsBuf reads up to n bytes incrementally into a vm.Buffer without up-front huge
// allocation, enforcing memLimit / MAX_SIZE / cooperative cancellation per chunk.
func readCharsBuf(s *State, r *bufio.Reader, n int64) (Value, bool, error) {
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
	if n < 0 || uint64(n) >= uint64(maxLuaSize) {
		return NilValue(), false, s.auxError("resulting string too large")
	}
	if s.memCtrl {
		if err := s.checkMem(n); err != nil {
			return NilValue(), false, err
		}
	}
	var b Buffer
	b.init(s)
	defer b.Close()
	rem := n
	cancelFn := s.nativeCancelFunc()
	for rem > 0 {
		if cancelFn != nil && rem < n {
			if cerr := cancelFn(); cerr != nil {
				return NilValue(), false, cerr
			}
		}
		want := int(min(rem, 32768))
		dst, perr := b.PrepSize(want)
		if perr != nil {
			return NilValue(), false, perr
		}
		got, err := r.Read(dst)
		if got > 0 {
			b.CommitSize(got)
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
			return NilValue(), false, ioReadErr{err}
		}
	}
	if b.Len() == 0 {
		return NilValue(), false, nil
	}
	v, rerr := b.Result()
	if rerr != nil {
		return NilValue(), false, rerr
	}
	return v, true, nil
}

func readOneItem(s *State, lf *luaFile, args []Value, narg int) (Value, bool, error) {
	r, rerr := s.ensureFileReader(lf)
	if rerr != nil {
		return NilValue(), false, rerr
	}
	fmtArg := args[narg-1]
	if fmtArg.IsNumber() {
		n, err := s.CheckInt(args, narg)
		if err != nil {
			return NilValue(), false, err
		}
		return readCharsBuf(s, r, n)
	}
	p, err := s.CheckString(args, narg)
	if err != nil {
		return NilValue(), false, err
	}
	p = CutAtNUL(p)
	if len(p) > 0 && p[0] == '*' {
		p = p[1:]
	}
	if len(p) == 0 {
		return NilValue(), false, s.ArgError(narg, "invalid format")
	}
	switch p[0] {
	case 'l':
		return readLineBuf(s, r, false)
	case 'L':
		return readLineBuf(s, r, true)
	case 'a':
		v, rerr := readAllBuf(s, r)
		if rerr != nil {
			return NilValue(), false, rerr
		}
		return v, true, nil
	case 'n':
		return readLuaNumber(s, r)
	default:
		return NilValue(), false, s.ArgError(narg, "invalid format")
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

func gRead(s *State, lf *luaFile, args []Value, firstArg int) ([]Value, error) {
	if lf.w != nil && lf.w.Buffered() > 0 {
		if err := lf.flushWriter(); err != nil {
			return s.FileResult(false, err, "")
		}
	}
	r, err := s.ensureFileReader(lf)
	if err != nil {
		return nil, err
	}
	nargs := len(args) - (firstArg - 1)
	if nargs <= 0 {
		v, _, err := readLineBuf(s, r, false)
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
				return s.FileResult(false, re.err, "")
			}
			return nil, err
		}
		return []Value{v}, nil
	}
	if nargs == 1 {
		v, _, err := readOneItem(s, lf, args, firstArg)
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
				return s.FileResult(false, re.err, "")
			}
			return nil, err
		}
		return []Value{v}, nil
	}
	if s.memCtrl {
		if err := s.checkMem(int64(nargs) * 16); err != nil {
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
	if err := th.ensureStack(s, baseTop+nargs+2); err != nil {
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
	for i := range nargs {
		if cancelFn != nil && i > 0 && (i&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		v, ok, err := readOneItem(s, lf, args, firstArg+i)
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
				return s.FileResult(false, re.err, "")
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

func nativeFileRead(s *State, args []Value) ([]Value, error) {
	lf, err := s.toOpenFile(args, 1)
	if err != nil {
		return nil, err
	}
	return gRead(s, lf, args, 2)
}

func gWrite(s *State, lf *luaFile, retFile Value, args []Value, firstArg int) ([]Value, error) {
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
				res, ferr := s.FileResult(false, err, "")
				if ferr != nil {
					return nil, ferr
				}
				return append(res, IntValue(written)), nil
			}
			if lf.bufMode == bufModeLine && strings.ContainsRune(chunk, '\n') {
				if err := lf.w.Flush(); err != nil {
					written := max(int64(0), totalBytes-int64(lf.w.Buffered()))
					lf.w.Reset(lf.f)
					res, ferr := s.FileResult(false, err, "")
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
			res, ferr := s.FileResult(false, err, "")
			if ferr != nil {
				return nil, ferr
			}
			return append(res, IntValue(totalBytes)), nil
		}
		return nil, nil
	}
	for narg := firstArg; narg <= len(args); narg++ {
		if cancelFn != nil && narg > firstArg && ((narg-firstArg)&1023) == 0 {
			if err := cancelFn(); err != nil {
				return nil, err
			}
		}
		str, err := s.CheckString(args, narg)
		if err != nil {
			return nil, err
		}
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
	return []Value{retFile}, nil
}

func nativeFileWrite(s *State, args []Value) ([]Value, error) {
	lf, err := s.toOpenFile(args, 1)
	if err != nil {
		return nil, err
	}
	return gWrite(s, lf, args[0], args, 2)
}

const maxArgLine = 250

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
				return nil, s.auxError("file is already closed")
			}
			// Match liolib.c:io_readline: format arguments start at stack slot 2 so
			// g_read reports bad format argument indices starting at #2.
			readArgs := make([]Value, 1+len(curFmts))
			readArgs[0] = NilValue()
			copy(readArgs[1:], curFmts)
			res, err := gRead(s, lf, readArgs, 2)
			if err != nil {
				return nil, err
			}
			if len(res) > 0 && !res[0].IsFalsy() {
				return res, nil
			}
			if len(res) > 1 && res[1].IsString() {
				// Propagate I/O error from f:lines() iterator (liolib.c:647-649).
				return nil, s.auxError(s.strOf(res[1]))
			}
			if curAutoClose && !lf.closed && !lf.isStd {
				freed := lf.memBytes()
				_ = lf.closeFile()
				s.subExtraMem(freed)
			}
			// liolib.c:656 returns 0 values at EOF (select('#', it()) == 0).
			return nil, nil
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
	if _, err := s.toOpenFile(args, 1); err != nil {
		return nil, err
	}
	n := len(args) - 1
	if err := s.ArgCheck(n <= maxArgLine, maxArgLine+2, "too many arguments"); err != nil {
		return nil, err
	}
	return makeLinesIter(s, args[0], args[1:], false)
}

func nativeIOLines(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		fileVal := s.registry().RawGetGoString(s, "_IO_input")
		// Match liolib.c:392-394: io.lines() validates default input via tofile -> "attempt to use a closed file".
		if _, err := s.toOpenFile([]Value{fileVal}, 1); err != nil {
			return nil, err
		}
		var fmts []Value
		if len(args) > 1 {
			fmts = args[1:]
		}
		if err := s.ArgCheck(len(fmts) <= maxArgLine, maxArgLine+2, "too many arguments"); err != nil {
			return nil, err
		}
		return makeLinesIter(s, fileVal, fmts, false)
	}
	fname, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	fname = CutAtNUL(fname)
	lf, err := openFileWithMode(fname, "r")
	if err != nil {
		reason, _ := formatOSReason(err)
		return nil, s.auxErrorf("cannot open file '%s' (%s)", fname, reason)
	}
	ud, err := s.tryNewFileUD(lf)
	if err != nil {
		return nil, err
	}
	if err := s.ArgCheck(len(args)-1 <= maxArgLine, maxArgLine+2, "too many arguments"); err != nil {
		freed := lf.memBytes()
		_ = lf.closeFile()
		s.subExtraMem(freed)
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
	s.registerStdFunc(osTbl, stdBuiltinOSClock)
	s.registerStdFunc(osTbl, stdBuiltinOSTime)
	s.registerStdFunc(osTbl, stdBuiltinOSDiffTime)
	s.registerStdFunc(osTbl, stdBuiltinOSDate)
	s.registerStdFunc(osTbl, stdBuiltinOSGetEnv)
	s.registerStdFunc(osTbl, stdBuiltinOSRemove)
	s.registerStdFunc(osTbl, stdBuiltinOSRename)
	s.registerStdFunc(osTbl, stdBuiltinOSTmpName)
	s.registerStdFunc(osTbl, stdBuiltinOSSetLocale)
	s.registerStdFunc(osTbl, stdBuiltinOSExecute)
	s.registerStdFunc(osTbl, stdBuiltinOSExit)
	return osTbl
}

func nativeOSTime(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{IntValue(time.Now().Unix())}, nil
	}
	if err := s.CheckType(args, 1, TypeTable); err != nil {
		return nil, err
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
				return 0, s.auxErrorf("field '%s' missing in date table", name)
			}
			return def, nil
		}
		iv, ok, err := s.coerceInt(v)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, s.auxErrorf("field '%s' is not an integer", name)
		}
		if iv < int64(math.MinInt32)+delta || iv > int64(math.MaxInt32)+delta {
			return 0, s.auxErrorf("field '%s' is out-of-bound", name)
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
		if err := s.tableSetStr(tblVal, s.intern.Intern(nf.name), nf.val); err != nil {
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

func nativeOSDiffTime(s *State, args []Value) ([]Value, error) {
	t1, err := s.CheckInt(args, 1)
	if err != nil {
		return nil, err
	}
	t2, err := s.CheckInt(args, 2)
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
	fmtStr, err := s.OptString(args, 1, "%c")
	if err != nil {
		return nil, err
	}
	tm := time.Now()
	if len(args) >= 2 && !args[1].IsNil() {
		sec, err := s.CheckInt(args, 2)
		if err != nil {
			return nil, err
		}
		// Match POSIX struct tm.tm_year (int32) representable range in loslib.c:os_date.
		const (
			minRepresentableUnix = -67768040609740800
			maxRepresentableUnix = 67768036191676799
		)
		if sec < minRepresentableUnix || sec > maxRepresentableUnix {
			return nil, s.auxError("date result cannot be represented in this installation")
		}
		tm = time.Unix(sec, 0)
		if y := int64(tm.Year()) - 1900; y < math.MinInt32 || y > math.MaxInt32 {
			return nil, s.auxError("date result cannot be represented in this installation")
		}
	}
	if strings.HasPrefix(fmtStr, "!") {
		tm = tm.UTC()
		fmtStr = fmtStr[1:]
	}
	if CutAtNUL(fmtStr) == "*t" {
		tbl, err := s.TryNewTable(0, 10)
		if err != nil {
			return nil, err
		}
		if s.memCtrl {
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
	var b Buffer
	b.init(s)
	defer b.Close()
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
			if err := b.WriteByte(fmtStr[i]); err != nil {
				return nil, err
			}
			continue
		}
		i++
		if i >= len(fmtStr) {
			return nil, s.ArgError(1, "invalid conversion specifier '%'")
		}
		convStart := i
		spec := fmtStr[i]
		// Support POSIX/C99 two-character %E / %O modifiers (loslib.c:LUA_STRFTIMEOPTIONS).
		if spec == 'E' || spec == 'O' {
			if i+1 >= len(fmtStr) {
				return nil, s.ArgError(1, fmt.Sprintf("invalid conversion specifier '%%%s'", CutAtNUL(fmtStr[convStart:])))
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
				return nil, s.ArgError(1, fmt.Sprintf("invalid conversion specifier '%%%s'", CutAtNUL(fmtStr[convStart:])))
			}
			i++
			spec = next
		}
		var werr error
		switch spec {
		case '%':
			werr = b.WriteByte('%')
		case 'Y':
			_, werr = b.WriteString(fmt.Sprintf("%04d", tm.Year()))
		case 'y':
			_, werr = b.WriteString(fmt.Sprintf("%02d", tm.Year()%100))
		case 'C':
			_, werr = b.WriteString(fmt.Sprintf("%02d", tm.Year()/100))
		case 'm':
			_, werr = b.WriteString(fmt.Sprintf("%02d", tm.Month()))
		case 'd':
			_, werr = b.WriteString(fmt.Sprintf("%02d", tm.Day()))
		case 'e':
			_, werr = b.WriteString(fmt.Sprintf("%2d", tm.Day()))
		case 'H':
			_, werr = b.WriteString(fmt.Sprintf("%02d", tm.Hour()))
		case 'I':
			h12 := tm.Hour() % 12
			if h12 == 0 {
				h12 = 12
			}
			_, werr = b.WriteString(fmt.Sprintf("%02d", h12))
		case 'p':
			if tm.Hour() < 12 {
				_, werr = b.WriteString("AM")
			} else {
				_, werr = b.WriteString("PM")
			}
		case 'M':
			_, werr = b.WriteString(fmt.Sprintf("%02d", tm.Minute()))
		case 'S':
			_, werr = b.WriteString(fmt.Sprintf("%02d", tm.Second()))
		case 'a':
			_, werr = b.WriteString(tm.Format("Mon"))
		case 'A':
			_, werr = b.WriteString(tm.Format("Monday"))
		case 'b', 'h':
			_, werr = b.WriteString(tm.Format("Jan"))
		case 'B':
			_, werr = b.WriteString(tm.Format("January"))
		case 'c':
			_, werr = b.WriteString(tm.Format("Mon Jan _2 15:04:05 2006"))
		case 'D', 'x':
			_, werr = b.WriteString(tm.Format("01/02/06"))
		case 'F':
			_, werr = b.WriteString(fmt.Sprintf("%04d-%02d-%02d", tm.Year(), tm.Month(), tm.Day()))
		case 'r':
			_, werr = b.WriteString(tm.Format("03:04:05 PM"))
		case 'R':
			_, werr = b.WriteString(fmt.Sprintf("%02d:%02d", tm.Hour(), tm.Minute()))
		case 'T', 'X':
			_, werr = b.WriteString(tm.Format("15:04:05"))
		case 'j':
			_, werr = b.WriteString(fmt.Sprintf("%03d", tm.YearDay()))
		case 'w':
			_, werr = b.WriteString(fmt.Sprintf("%d", tm.Weekday()))
		case 'u':
			u := int(tm.Weekday())
			if u == 0 {
				u = 7
			}
			_, werr = b.WriteString(fmt.Sprintf("%d", u))
		case 'U':
			_, werr = b.WriteString(fmt.Sprintf("%02d", (tm.YearDay()-1+7-int(tm.Weekday()))/7))
		case 'W':
			monWday := (int(tm.Weekday()) + 6) % 7
			_, werr = b.WriteString(fmt.Sprintf("%02d", (tm.YearDay()-1+7-monWday)/7))
		case 'g':
			isoY, _ := tm.ISOWeek()
			_, werr = b.WriteString(fmt.Sprintf("%02d", isoY%100))
		case 'G':
			isoY, _ := tm.ISOWeek()
			_, werr = b.WriteString(fmt.Sprintf("%04d", isoY))
		case 'V':
			_, isoW := tm.ISOWeek()
			_, werr = b.WriteString(fmt.Sprintf("%02d", isoW))
		case 'n':
			werr = b.WriteByte('\n')
		case 't':
			werr = b.WriteByte('\t')
		case 'Z':
			zone, _ := tm.Zone()
			_, werr = b.WriteString(zone)
		case 'z':
			_, werr = b.WriteString(tm.Format("-0700"))
		default:
			return nil, s.ArgError(1, fmt.Sprintf("invalid conversion specifier '%%%s'", CutAtNUL(fmtStr[convStart:])))
		}
		if werr != nil {
			return nil, werr
		}
	}
	v, err := b.Result()
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeOSGetEnv(s *State, args []Value) ([]Value, error) {
	key, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	v, ok := os.LookupEnv(CutAtNUL(key))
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
	fname, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	fname = CutAtNUL(fname)
	if err := os.Remove(fname); err != nil {
		return s.fileResultNamed(false, err, fname)
	}
	return []Value{TrueValue()}, nil
}

func nativeOSRename(s *State, args []Value) ([]Value, error) {
	oldName, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	newName, err := s.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(CutAtNUL(oldName), CutAtNUL(newName)); err != nil {
		return s.FileResult(false, err, "")
	}
	return []Value{TrueValue()}, nil
}

func nativeOSTmpName(s *State, _ []Value) ([]Value, error) {
	f, err := os.CreateTemp("", "moelua_name_*")
	if err != nil {
		return nil, s.auxError("unable to generate a unique filename")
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
	ls, err := s.TryIntern(name)
	if err != nil {
		return nil, err
	}
	return []Value{StringValue(ls)}, nil
}

var localeCategoryNames = []string{"all", "collate", "ctype", "monetary", "numeric", "time"}

func nativeOSSetLocale(s *State, args []Value) ([]Value, error) {
	hasLoc := len(args) >= 1 && !args[0].IsNil()
	var loc string
	if hasLoc {
		var err error
		loc, err = s.CheckString(args, 1)
		if err != nil {
			return nil, err
		}
		loc = CutAtNUL(loc)
	}
	if _, err := s.CheckOption(args, 2, "all", localeCategoryNames); err != nil {
		return nil, err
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
	cmdStr, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	cmdStr = CutAtNUL(cmdStr)
	if err := s.checkPreCancel(); err != nil {
		return nil, err
	}
	if cancelFn := s.nativeCancelFunc(); cancelFn != nil {
		if cerr := cancelFn(); cerr != nil {
			return nil, cerr
		}
	}
	// Flush buffered output streams before spawning the child process.
	s.flushOpenFiles()
	cmd := shellCommand(s.ctx, cmdStr)
	s.inheritedStdStreams(cmd)
	s.childExecDepth.Add(1)
	defer s.childExecDepth.Add(-1)
	err = cmd.Run()
	if s.ctx != nil {
		if cerr := s.ctx.Err(); cerr != nil {
			s.abortErr = cerr
			return nil, cerr
		}
	}
	return s.ExecResult(err)
}

func nativeOSExit(s *State, args []Value) ([]Value, error) {
	code := 0
	if len(args) >= 1 && !args[0].IsNil() {
		if args[0].IsBool() {
			if args[0].IsFalse() {
				code = 1
			}
		} else {
			v, err := s.OptInt(args, 1, 0)
			if err != nil {
				return nil, err
			}
			code = int(v)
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
	key := s.intern.Intern(name)
	if uv := s.ClosureUpvalue(1); !uv.IsNone() {
		return s.tableGetStrAny(uv, key)
	}
	pkg := s.pkgTbl()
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
	name, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	name = CutAtNUL(name)
	var key *LuaString
	if args[0].IsString() && len(s.strOf(args[0])) == len(name) {
		key = s.asString(args[0])
	} else {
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
	name, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	name = CutAtNUL(name)
	pathVal, err := s.pkgField("path")
	if err != nil {
		return nil, err
	}
	if !pathVal.IsString() && !pathVal.IsNumber() {
		return nil, s.auxError("'package.path' must be a string")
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
		return nil, s.auxError(msg)
	}
	return []Value{res[0], StringValue(fnameLS)}, nil
}

func nativeSearcherC(s *State, args []Value) ([]Value, error) {
	name, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	name = CutAtNUL(name)
	cpathVal, err := s.pkgField("cpath")
	if err != nil {
		return nil, err
	}
	if !cpathVal.IsString() && !cpathVal.IsNumber() {
		return nil, s.auxError("'package.cpath' must be a string")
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
		return nil, s.auxError(msg)
	}
	ls, ierr := s.TryIntern(errmsg)
	if ierr != nil {
		return nil, ierr
	}
	return []Value{StringValue(ls)}, nil
}

func nativeSearcherCroot(s *State, args []Value) ([]Value, error) {
	name, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	name = CutAtNUL(name)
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
		return nil, s.auxError("'package.cpath' must be a string")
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
		return nil, s.auxError(msg)
	}
	ls, ierr := s.TryIntern(errmsg)
	if ierr != nil {
		return nil, ierr
	}
	return []Value{StringValue(ls)}, nil
}

func nativeRequire(s *State, args []Value) ([]Value, error) {
	name, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	name = CutAtNUL(name)
	var key *LuaString
	if args[0].IsString() && len(s.strOf(args[0])) == len(name) {
		key = s.asString(args[0])
	} else {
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
		return nil, s.auxError("'package.searchers' must be a table")
	}
	st := s.asTable(sv)
	th.stackSlice(s.arena)[baseTop+1] = sv
	cancelFn := s.nativeCancelFunc()
	var errs strings.Builder
	errMem := s.beginTempMem()
	defer errMem.release()
	syncErrBuf := func() {
		if s.memCtrl {
			errMem.track(int64(errs.Len()))
		}
	}
	errWork := 0
	hasErrPrefix := false
	ensureErrPrefix := func() error {
		if hasErrPrefix {
			return nil
		}
		if s.memCtrl {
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
			return nil, s.auxError(errs.String())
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
			if s.memCtrl {
				if merr := errMem.check(int64(errs.Len())+int64(len(smsg)), 64); merr != nil {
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
	errMem.release()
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
	if outLen >= math.MaxInt64-int64(luaStringHeaderSize) {
		return 0, luastdlib.ErrStringTooLarge
	}
	if s.memCtrl {
		if err := s.checkMem(stringAllocBytes(outLen)); err != nil {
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
				if s.memCtrl {
					if err := s.checkMem(stringAllocBytes(int64(cur.Len()) + int64(len(piece)))); err != nil {
						return err
					}
				}
				return writeStringWithCancel(&cur, piece, cancelFn, &copyWork)
			}
			if semi > 0 {
				if s.memCtrl {
					if err := s.checkMem(stringAllocBytes(int64(cur.Len()) + int64(semi))); err != nil {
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
	name = CutAtNUL(name)
	path = CutAtNUL(path)
	sep = CutAtNUL(sep)
	rep = CutAtNUL(rep)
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
		if s.memCtrl {
			if merr := s.checkMem(stringAllocBytes(int64(errBuf.Len()) + addLen)); merr != nil {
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
	if s.memCtrl {
		if err := s.checkMem(int64(errBuf.Len()) + 49); err != nil {
			return "", "", err
		}
	}
	errBuf.WriteByte('\'')
	return "", errBuf.String(), nil
}

func nativePackageSearchPath(s *State, args []Value) ([]Value, error) {
	name, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	path, err := s.CheckString(args, 2)
	if err != nil {
		return nil, err
	}
	sep, err := s.OptString(args, 3, ".")
	if err != nil {
		return nil, err
	}
	rep, err := s.OptString(args, 4, string(filepath.Separator))
	if err != nil {
		return nil, err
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
	if _, err := s.CheckString(args, 1); err != nil {
		return nil, err
	}
	if _, err := s.CheckString(args, 2); err != nil {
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
	if s.memCtrl {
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
	if fn == nil {
		return
	}
	v, err := s.TryAllocNative(fn)
	if err != nil {
		_ = s.ConsumeMemErr()
		return
	}
	_ = s.AddSearcherValue(v)
}

// AddSearcherValue appends an existing Lua callable value to package.searchers.
func (s *State) AddSearcherValue(fn Value) error {
	pkg := s.pkgTbl()
	if pkg == nil {
		return nil
	}
	sv := pkg.RawGetStr(s, s.intern.Intern("searchers"))
	if !sv.IsTable() {
		return nil
	}
	st := s.asTable(sv)
	if s.memCtrl {
		mark := s.PinTempMark()
		s.PinTemp(fn)
		defer s.UnpinTemp(mark)
	}
	st.RawSetInt(s, st.Len(s)+1, fn)
	return s.ConsumeMemErr()
}

func searchFSModule(s *State, fsys fs.FS, args []Value) ([]Value, error) {
	name, err := s.CheckString(args, 1)
	if err != nil {
		return nil, err
	}
	name = CutAtNUL(name)
	pathStr := defaultLuaPath
	if pkg := s.pkgTbl(); pkg != nil {
		if pv := pkg.RawGetStr(s, s.intern.Intern("path")); pv.IsString() {
			pathStr = s.strOf(pv)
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
		if s.memCtrl {
			if err := s.checkMem(stringAllocBytes(int64(tried.Len()) + add)); err != nil {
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
		fn, err := s.LoadChunkReader(f, "@"+cand)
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
