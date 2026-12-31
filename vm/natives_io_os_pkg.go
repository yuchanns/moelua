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
	customIn     io.Reader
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

func (lf *luaFile) isOpen() bool {
	return lf != nil && !lf.closed && (lf.f != nil || lf.customIn != nil)
}

func (lf *luaFile) inputReader(s *State) io.Reader {
	if lf.customIn != nil {
		if isMemoryReader(lf.customIn) {
			return lf.customIn
		}
		// Reuse stateCloseReader both to stop immediately when a Read callback closes s
		// and to hide external *bufio.Reader from bufio.NewReaderSize (without latching EOF
		// across separate io.read / ReadStdinLine calls on persistent stdin streams).
		return &stateCloseReader{r: lf.customIn, s: s, noLatchEOF: true}
	}
	return lf.f
}

// closedLuaFile and unopenedLuaFile are immutable sentinels shared by file Userdata
// handles so closed and incompletely opened handles retain zero per-file Go heap payloads:
//   - closedLuaFile mirrors liolib.c:newprefile (closef == NULL -> io.type == "closed file").
//   - unopenedLuaFile mirrors liolib.c:newfile before fopen succeeds (closef != NULL, f == NULL
//     -> io.type == "file", ignored by __gc without closing).
var (
	closedLuaFile   = &luaFile{closed: true}
	unopenedLuaFile = &luaFile{}
)

const (
	luaFileStructBytes = int64(unsafe.Sizeof(luaFile{})) + int64(unsafe.Sizeof(fileInner{}))
	execCmdBaseBytes   = int64(unsafe.Sizeof(exec.Cmd{})) + 3*int64(unsafe.Sizeof(""))
	openFilePtrBytes   = int64(unsafe.Sizeof((*fileInner)(nil)))
)

func (lf *luaFile) memBytes() int64 {
	if !lf.isOpen() {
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
	lf.r = bufio.NewReaderSize(lf.inputReader(s), defaultBufSize)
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
	if lf.customIn != nil {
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
	if !lf.isOpen() {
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

// writeBufioOutput streams str into dst in chunks bounded by dst.Available() so
// bufio.Writer.WriteString never flushes internally or forwards str to an underlying
// io.StringWriter. When the buffer fills with more bytes remaining, it flushes explicitly
// and aborts on write error, State.Close, or deferred close before reading the next slice.
func (s *State) writeBufioOutput(dst *bufio.Writer, str string) bool {
	for len(str) > 0 {
		avail := dst.Available()
		if avail == 0 {
			if err := dst.Flush(); err != nil || s.IsClosed() || s.closeDeferred {
				return false
			}
			avail = dst.Available()
			if avail == 0 {
				return false
			}
		}
		chunk := min(len(str), avail)
		if _, err := dst.WriteString(str[:chunk]); err != nil {
			return false
		}
		str = str[chunk:]
	}
	return true
}

// writeLuaOutput writes str to w without exposing borrowed Arena or external string
// backing memory to custom Go io.Writer / io.StringWriter implementations that may retain
// strings across Lua GC, external release, or State.Close. Standard library terminal sinks
// that copy synchronously or discard (*os.File, *bytes.Buffer, *strings.Builder, io.Discard)
// avoid extra copies.
func (s *State) writeLuaOutput(w io.Writer, str string) {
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
	case *bufio.Writer:
		_ = s.writeBufioOutput(dst, str)
	default:
		if sw, ok := w.(io.StringWriter); ok {
			_, _ = sw.WriteString(strings.Clone(str))
		} else {
			_, _ = w.Write([]byte(str))
		}
	}
}

func isWarnControl(msg, ctrl string) bool {
	return len(msg) >= len(ctrl) && msg[:len(ctrl)] == ctrl && (len(msg) == len(ctrl) || msg[len(ctrl)] == 0)
}

func (s *State) emitWarningFragment(msg string, toCont bool, borrowedVal Value, truncNUL bool) {
	if s.IsClosed() || s.closeDeferred {
		return
	}
	if fn := s.warnFn; fn != nil {
		if truncNUL {
			msg = cStringPrefix(msg)
		}
		if !borrowedVal.IsNil() && len(msg) > 0 {
			msg = strings.Clone(msg)
		}
		fn(msg, toCont)
		return
	}
	var writePrefix bool
	switch s.warnMode {
	case warnStateOff:
		if !toCont && isWarnControl(msg, "@on") {
			s.warnMode = warnStateOn
		}
		return
	case warnStateOn:
		if !toCont && len(msg) > 0 && msg[0] == '@' {
			if isWarnControl(msg, "@off") {
				s.warnMode = warnStateOff
			}
			return
		}
		if toCont {
			s.warnMode = warnStateCont
		}
		writePrefix = true
	case warnStateCont:
		if !toCont {
			s.warnMode = warnStateOn
		}
	}
	w := s.errOut
	if w == io.Discard {
		return
	}
	if truncNUL {
		msg = cStringPrefix(msg)
	}
	dstBuf, isBuf := w.(*bufio.Writer)
	if isBuf {
		need := len(msg)
		if writePrefix {
			need += len("Lua warning: ")
		}
		if !toCont {
			need++
		}
		if dstBuf.Available() < need {
			var pin tempPin
			if borrowedVal.IsGCObject() {
				pin = s.pinTempValues(borrowedVal, NilValue(), NilValue())
			}
			ok := true
			if writePrefix {
				ok = s.writeBufioOutput(dstBuf, "Lua warning: ")
			}
			if ok {
				ok = s.writeBufioOutput(dstBuf, msg)
			}
			if ok && !toCont {
				_ = s.writeBufioOutput(dstBuf, "\n")
			}
			pin.unpin(s)
			return
		}
	}
	if isBuf || isTerminalPrintWriter(w) {
		// Standard terminal sinks (*os.File, *bytes.Buffer, *strings.Builder) and *bufio.Writer
		// with enough room for this fragment all implement io.StringWriter and copy synchronously
		// without flushing or invoking host callbacks.
		sw := w.(io.StringWriter)
		if writePrefix {
			_, _ = sw.WriteString("Lua warning: ")
		}
		_, _ = sw.WriteString(msg)
		if !toCont {
			_, _ = sw.WriteString("\n")
		}
		return
	}
	if sw, ok := w.(io.StringWriter); ok {
		if !borrowedVal.IsNil() && len(msg) > 0 {
			msg = strings.Clone(msg)
		}
		if writePrefix {
			_, _ = sw.WriteString("Lua warning: ")
			if s.IsClosed() || s.closeDeferred {
				return
			}
		}
		_, _ = sw.WriteString(msg)
		if !toCont && !s.IsClosed() && !s.closeDeferred {
			_, _ = sw.WriteString("\n")
		}
		return
	}
	var pin tempPin
	if borrowedVal.IsGCObject() {
		pin = s.pinTempValues(borrowedVal, NilValue(), NilValue())
	}
	if writePrefix {
		_, _ = w.Write([]byte("Lua warning: "))
		if s.IsClosed() || s.closeDeferred {
			pin.unpin(s)
			return
		}
	}
	_, _ = w.Write([]byte(msg))
	if !toCont && !s.IsClosed() && !s.closeDeferred {
		_, _ = w.Write([]byte("\n"))
	}
	pin.unpin(s)
}

// warnError emits Lua 5.5.1's 5-fragment warning for an error during finalization
// (matching PUC-Rio lstate.c:413-424 luaE_warnerror).
func (s *State) warnError(where string, errVal Value) {
	if s.IsClosed() || s.closeDeferred {
		return
	}
	if s.warnFn == nil {
		if s.warnMode == warnStateOff {
			return
		}
		if s.errOut == io.Discard {
			s.warnMode = warnStateOn
			return
		}
	}
	msg := "error object is not a string"
	var msgVal Value
	var pin tempPin
	if errVal.IsString() {
		msg = cStringPrefix(s.strVal(errVal))
		if len(msg) > 0 {
			msgVal = errVal
			if s.warnFn != nil || !isTerminalPrintWriter(s.errOut) {
				pin = s.pinTempValues(errVal, NilValue(), NilValue())
			}
		}
	}
	s.emitWarningFragment("error in ", true, NilValue(), false)
	s.emitWarningFragment(where, true, NilValue(), false)
	s.emitWarningFragment(" (", true, NilValue(), false)
	s.emitWarningFragment(msg, true, msgVal, false)
	s.emitWarningFragment(")", false, NilValue(), false)
	pin.unpin(s)
}

func nativeWarn(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		_, err := s.checkStringArg(args, 0)
		return nil, err
	}
	reread := false
	for i := range args {
		if !reread && args[i].IsString() {
			continue
		}
		res, err := s.checkStringArgRes(args, i)
		if err != nil {
			return nil, err
		}
		reread = reread || res.gcRan
	}
	last := len(args) - 1
	if !reread && s.warnFn == nil && s.warnMode == warnStateOff {
		if !s.IsClosed() && !s.closeDeferred && args[last].IsString() && isWarnControl(s.strVal(args[last]), "@on") {
			s.warnMode = warnStateOn
		}
		return nil, nil
	}
	for i := range args {
		if s.IsClosed() || s.closeDeferred {
			return nil, nil
		}
		a := s.nativeArgSlot(i, args[i])
		if a.IsNumber() {
			// Match lbaselib.c:53-54 (lua_tostring on each argument): if a prior fragment
			// callback rewrote slot i to a number, coerce it in place, charge memory, and check GC.
			res, err := s.coerceArgString(i, a, NilValue(), NilValue())
			if err != nil {
				return nil, err
			}
			if s.IsClosed() || s.closeDeferred {
				return nil, nil
			}
			a = res.val
		}
		if a.IsString() {
			s.emitWarningFragment(s.strVal(a), i < last, a, true)
		} else {
			s.emitWarningFragment(s.FormatValue(a), i < last, NilValue(), false)
		}
	}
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
	if errors.As(err, &lre) || errors.Is(err, errCoroCloseSelf) || errors.Is(err, ErrStateClosed) {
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

type byteReadReader interface {
	io.Reader
	io.ByteReader
}

type fileErrByteStream struct {
	r byteReadReader
}

func (f fileErrByteStream) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, wrapStreamReadErr(err)
	}
	return n, err
}

func (f fileErrByteStream) ReadByte() (byte, error) {
	b, err := f.r.ReadByte()
	if err != nil && !errors.Is(err, io.EOF) {
		return b, wrapStreamReadErr(err)
	}
	return b, err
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

// tmplStdFile tags a standard stream slot in a frozen Template's GoRefs so each cloned
// State binds all aliases of the same stream to one isolated per-State *luaFile.
type tmplStdFile uint8

func stdOSFile(idx int) *os.File {
	switch idx {
	case 0:
		return os.Stdin
	case 1:
		return os.Stdout
	default:
		return os.Stderr
	}
}

func (s *State) stdFileIndex(lf *luaFile) int {
	for i, sf := range s.stdFiles {
		if sf != nil && sf == lf {
			return i
		}
	}
	return -1
}

func (s *State) stdFile(idx int) *luaFile {
	if s.stdFiles[idx] == nil {
		s.stdFiles[idx] = &luaFile{f: stdOSFile(idx), isStd: true}
	}
	return s.stdFiles[idx]
}

// SetInput redirects io.stdin, default io.read/io.lines, loadfile() from stdin,
// debug.debug(), and StdinReader/ReadStdinLine to r. Passing nil restores os.Stdin.
// Child processes (os.execute, io.popen) inherit r directly when r is an *os.File;
// non-*os.File Go io.Reader values use /dev/null for child stdin to avoid deadlocks,
// concurrent reader races, and pre-draining host streams.
func (s *State) SetInput(r io.Reader) {
	if s == nil || s.IsClosed() {
		return
	}
	lf := s.stdFile(0)
	lf.customIn = r
	if r != nil && lf.w != nil {
		s.subExtraMem(int64(lf.w.Size()))
		lf.w = nil
	}
	if lf.r != nil {
		lf.r.Reset(lf.inputReader(s))
	}
}

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func (s *State) isClosedOrClosing() bool {
	return s.IsClosed() || s.closeDeferred
}

func isMemoryReader(r io.Reader) bool {
	switch r.(type) {
	case *strings.Reader, *bytes.Reader, *bytes.Buffer:
		return true
	default:
		return false
	}
}

func wrapStreamReadErr(err error) error {
	if errors.Is(err, ErrStateClosed) || isMemError(err) {
		return err
	}
	return WrapFileError(err)
}

// stateCloseReader wraps a host io.Reader ahead of bufio.Reader so streaming stops
// immediately if a Read callback closes the State or reaches io.EOF (matching lauxlib.c:764-767
// so canonical-mode TTY/PTY inputs do not wait for another EOF after the first).
type stateCloseReader struct {
	r          io.Reader
	s          *State
	eof        bool
	noLatchEOF bool
}

func (cr *stateCloseReader) Read(p []byte) (int, error) {
	if cr.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	if cr.eof {
		return 0, io.EOF
	}
	n, err := cr.r.Read(p)
	if cr.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	if !cr.noLatchEOF && errors.Is(err, io.EOF) {
		cr.eof = true
	}
	return n, err
}

// fileErrByteReader wraps a *bufio.Reader as a single-pointer value so boxing it into
// loadPeekReader avoids an extra allocation while preserving ReadByte and unread trailing
// bytes and classifying non-EOF read errors as ErrorFile.
type fileErrByteReader struct {
	br *bufio.Reader
}

func (f fileErrByteReader) Read(p []byte) (int, error) {
	n, err := f.br.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, wrapStreamReadErr(err)
	}
	return n, err
}

func (f fileErrByteReader) ReadByte() (byte, error) {
	b, err := f.br.ReadByte()
	if err != nil && !errors.Is(err, io.EOF) {
		return b, wrapStreamReadErr(err)
	}
	return b, err
}

func (f fileErrByteReader) Buffered() int { return f.br.Buffered() }

func (f fileErrByteReader) Discard(n int) (int, error) { return f.br.Discard(n) }

func (f fileErrByteReader) Peek(n int) ([]byte, error) {
	b, err := f.br.Peek(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return b, wrapStreamReadErr(err)
	}
	return b, err
}

// bufferedCloseReader embeds stateCloseReader and bufio.Reader in a single allocation so
// DoFile and custom-reader DoReader keep identical allocation counts to bufio.NewReader(r)
// while checking State close, latching io.EOF, and classifying read errors as ErrorFile.
type bufferedCloseReader struct {
	fileErrByteReader
	cr stateCloseReader
	br bufio.Reader
}

func newBufferedCloseReader(r io.Reader, s *State) *bufferedCloseReader {
	b := &bufferedCloseReader{cr: stateCloseReader{r: r, s: s}}
	b.br.Reset(&b.cr)
	b.fileErrByteReader.br = &b.br
	return b
}

type peekReader interface {
	io.Reader
	Peek(int) ([]byte, error)
	Buffered() int
	Discard(int) (int, error)
}

type loadPeekReader interface {
	peekReader
	io.ByteReader
}

// statePeekReader wraps a caller-owned buffered reader (such as *bufio.Reader,
// State.StdinReader, or thin wrappers like struct{ *bufio.Reader; io.Closer }) for a
// single compile or load call so unread trailing bytes are preserved without permanently
// mutating the shared reader, while latching io.EOF for this call and stopping immediately
// if an underlying callback closes s. When wrapFileErr is true (LoadReader/LoadFile),
// non-EOF read errors are classified as ErrorFile; when false (CompileReader), raw errors
// pass through unchanged.
type statePeekReader struct {
	br          peekReader
	s           *State
	wrapFileErr bool
	eof         bool
}

func (f *statePeekReader) wrapErr(err error) error {
	if f.wrapFileErr {
		return wrapStreamReadErr(err)
	}
	return err
}

func (f *statePeekReader) Read(p []byte) (int, error) {
	if f.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	if f.eof && f.br.Buffered() == 0 {
		return 0, io.EOF
	}
	n, err := f.br.Read(p)
	if f.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	if errors.Is(err, io.EOF) {
		f.eof = true
		return n, io.EOF
	}
	if err != nil {
		return n, f.wrapErr(err)
	}
	return n, nil
}

func (f *statePeekReader) Buffered() int { return f.br.Buffered() }

func (f *statePeekReader) Discard(n int) (int, error) {
	if f.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	k, err := f.br.Discard(n)
	if f.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return k, f.wrapErr(err)
	}
	return k, err
}

func (f *statePeekReader) Peek(n int) ([]byte, error) {
	if f.s.isClosedOrClosing() {
		return nil, ErrStateClosed
	}
	latchedEOF := false
	if f.eof {
		avail := f.br.Buffered()
		if avail == 0 {
			return nil, io.EOF
		}
		if n > avail {
			n = avail
			latchedEOF = true
		}
	}
	b, err := f.br.Peek(n)
	if f.s.isClosedOrClosing() {
		return nil, ErrStateClosed
	}
	if errors.Is(err, io.EOF) {
		f.eof = true
		return b, io.EOF
	}
	if err != nil {
		return b, f.wrapErr(err)
	}
	if latchedEOF {
		return b, io.EOF
	}
	return b, nil
}

// stateLoadPeekReader extends statePeekReader with io.ByteReader for caller-owned buffered
// readers passed to LoadReader/LoadFile (including bytecode.UndumpReader).
type stateLoadPeekReader struct {
	statePeekReader
	byteReader io.ByteReader
}

func (f *stateLoadPeekReader) ReadByte() (byte, error) {
	if f.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	if f.eof && f.br.Buffered() == 0 {
		return 0, io.EOF
	}
	b, err := f.byteReader.ReadByte()
	if f.s.isClosedOrClosing() {
		return 0, ErrStateClosed
	}
	if errors.Is(err, io.EOF) {
		f.eof = true
		return b, io.EOF
	}
	if err != nil {
		return b, f.wrapErr(err)
	}
	return b, nil
}

// UndumpReader streams and verifies a Lua 5.5.1 binary chunk from r, classifying non-EOF
// underlying read errors as ErrorFile and malformed/truncated bytecode as ErrorSyntax while
// preserving caller-owned buffered readers.
func UndumpReader(r io.Reader) (*bytecode.Proto, error) {
	if r == nil {
		return nil, WrapFileError(fmt.Errorf("undump: nil reader"))
	}
	br, ok := r.(byteReadReader)
	if !ok {
		br = bufio.NewReader(r)
	}
	p, err := bytecode.UndumpReader(fileErrByteStream{r: br}, nil)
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
	if r.s.isClosedOrClosing() {
		r.eof = true
		return 0, ErrStateClosed
	}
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
	if r.s.isClosedOrClosing() || errors.Is(err, ErrStateClosed) {
		r.eof = true
		return 0, ErrStateClosed
	}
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
	if !res[0].IsString() && !res[0].IsNumber() {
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
	if res[0].IsString() {
		piece = r.s.strVal(res[0])
	} else {
		var (
			pieceVal Value
			cerr     error
		)
		piece, pieceVal, _, cerr = r.s.coerceValStringRooted(res[0], NilValue())
		if r.s.isClosedOrClosing() || errors.Is(cerr, ErrStateClosed) {
			r.eof = true
			return 0, ErrStateClosed
		}
		if cerr != nil {
			r.eof = true
			return 0, cerr
		}
		res[0] = pieceVal
	}
	if piece == "" {
		r.eof = true
		return 0, io.EOF
	}
	n := copy(p, piece)
	if n < len(piece) {
		rem := len(piece) - n
		if r.temp != nil {
			if err := r.temp.addWithRoots(r.s, int64(rem), res[:1]); err != nil {
				r.eof = true
				return 0, err
			}
			// Re-fetch zero-copy view in case emergency GC ran while res[0] was rooted.
			if res[0].IsString() {
				piece = r.s.strVal(res[0])
			}
		}
		// Clone only the uncopied remainder so Arena GC cannot invalidate r.cur across Read calls.
		r.cur = strings.Clone(piece[n:])
		r.off = 0
	}
	return n, nil
}

// LoadOptions configures chunk loading mode, environment binding, and file-header stripping.
// The zero value accepts both text and binary chunks ("bt") and binds the State's global _ENV.
type LoadOptions struct {
	Mode        string
	HasMode     bool
	Env         Value
	HasEnv      bool
	StripHeader bool
}

func resolveLoadOptions(opts []LoadOptions) LoadOptions {
	if len(opts) == 0 {
		return LoadOptions{Mode: "bt"}
	}
	return resolveLoadOpt(opts[0])
}

func resolveLoadOpt(opt LoadOptions) LoadOptions {
	if !opt.HasMode {
		opt.Mode = "bt"
		return opt
	}
	switch opt.Mode {
	case "t", "bt", "b", "tb", "B", "Bt", "tB", "bB", "Bb", "":
		return opt
	}
	opt.Mode = cStringPrefix(opt.Mode)
	return opt
}

func checkBinaryMode(chunkName, mode string, allowFixed bool) (bool, error) {
	if strings.IndexByte(mode, 'B') >= 0 {
		if !allowFixed {
			return false, WrapSyntaxError(fmt.Errorf("%s: bad binary format (truncated fixed buffer)", undumpDisplayName(chunkName)))
		}
		return true, nil
	}
	if mode != "b" && mode != "bt" && mode != "tb" && strings.IndexByte(mode, 'b') < 0 {
		return false, WrapSyntaxError(fmt.Errorf("attempt to load a binary chunk (mode is '%s')", mode))
	}
	return false, nil
}

func checkTextMode(mode string) error {
	if mode != "t" && mode != "bt" && mode != "tb" && strings.IndexByte(mode, 't') < 0 {
		return WrapSyntaxError(fmt.Errorf("attempt to load a text chunk (mode is '%s')", mode))
	}
	return nil
}

func undumpDisplayName(chunkName string) string {
	if len(chunkName) == 0 {
		return ""
	}
	switch chunkName[0] {
	case '@', '=':
		return chunkName[1:]
	case 0x1b:
		return "binary string"
	default:
		return chunkName
	}
}

// wrapUndumpErr formats structured bytecode.FormatError failures using PUC-Rio
// lundump.c:45-48,399-403 ("%s: bad binary format (%s)") while preserving ErrorMemory,
// ErrorFile, ErrStateClosed, and Lua reader errors untouched.
func wrapUndumpErr(chunkName string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrStateClosed) {
		return ErrStateClosed
	}
	var fe *bytecode.FormatError
	if errors.As(err, &fe) {
		return WrapSyntaxError(fmt.Errorf("%s: bad binary format (%s)", undumpDisplayName(chunkName), fe.Reason))
	}
	return WrapSyntaxError(err)
}

func (s *State) undumpBytes(data []byte, chunkName string, fixed bool) (*bytecode.Proto, error) {
	if s.memLimit > 0 {
		return s.undumpBytesLimited(data, chunkName, fixed)
	}
	var (
		p   *bytecode.Proto
		err error
	)
	if fixed {
		p, err = bytecode.UndumpFixed(data, nil)
	} else {
		p, err = bytecode.Undump(data, nil)
	}
	if err != nil {
		return nil, wrapUndumpErr(chunkName, err)
	}
	return p, nil
}

//go:noinline
func (s *State) undumpBytesLimited(data []byte, chunkName string, fixed bool) (*bytecode.Proto, error) {
	var temp tempMemTracker
	defer temp.release(s)
	checkMem := func(n int64) error {
		return temp.set(s, n)
	}
	var (
		p   *bytecode.Proto
		err error
	)
	if fixed {
		p, err = bytecode.UndumpFixed(data, checkMem)
	} else {
		p, err = bytecode.Undump(data, checkMem)
	}
	if err != nil {
		return nil, wrapUndumpErr(chunkName, err)
	}
	return p, nil
}

// savedCompileTrack snapshots the enclosing compile-scope tracking state on Thread by value
// (zero heap allocation, zero closeSlotPool allocation for empty scopes, exact across nesting).
type savedCompileTrack struct {
	scope      savedCloseScope
	savedTop   int32
	closeLevel int32
	active     bool
}

type compileScope struct {
	th            *Thread
	prevTrack     savedCompileTrack
	savedNCcalls  int
	closeLevel    int
	savedNFrame   int
	savedTop      int
	savedScope    savedCloseScope
	savedScopeSeq uint64
	tracking      bool
}

func (s *State) beginCompileScope(trackScope bool) compileScope {
	th := s.cur()
	cs := compileScope{
		savedNCcalls:  s.nCcalls,
		th:            th,
		savedScopeSeq: s.nextCloseScopeID,
	}
	if th != nil {
		if th.nframe == 0 {
			cs.closeLevel = th.top
		} else {
			cs.closeLevel = s.luaFrameTop(th)
		}
		cs.savedNFrame = th.nframe
		cs.savedTop = th.top
		cs.savedScope = th.saveCloseScope()
		if trackScope && (cs.savedScope.id != 0 || th.compileTracking) {
			cs.tracking = true
			cs.prevTrack = savedCompileTrack{
				scope:      savedCloseScope{id: th.compileScopeID, frame: th.compileScopeFr},
				savedTop:   th.compileSavedTop,
				closeLevel: th.compileCloseLvl,
				active:     th.compileTracking,
			}
			th.compileTracking = true
			th.compileScopeID = cs.savedScope.id
			th.compileScopeFr = cs.savedScope.frame
			th.compileSavedTop = int32(cs.savedTop)
			th.compileCloseLvl = int32(cs.closeLevel)
		}
		th.nny++
	}
	return cs
}

// popCompileTrack reads back any outer CloseScope/top updates observed on th during compilation,
// restores the enclosing compileScope's tracking state, and monotonically propagates any closed
// outer scope or reduced stack top back to the enclosing compileScope.
func (cs *compileScope) popCompileTrack() (savedCloseScope, int, int) {
	savedScope := cs.savedScope
	savedTop := cs.savedTop
	closeLevel := cs.closeLevel
	if !cs.tracking || cs.th == nil {
		return savedScope, savedTop, closeLevel
	}
	th := cs.th
	savedScope = savedCloseScope{id: th.compileScopeID, frame: th.compileScopeFr}
	savedTop = int(th.compileSavedTop)
	closeLevel = int(th.compileCloseLvl)
	cs.tracking = false
	if cs.prevTrack.active {
		prev := cs.prevTrack
		if savedScope.id < prev.scope.id {
			prev.scope = savedScope
		}
		if int32(savedTop) < prev.savedTop {
			prev.savedTop = int32(savedTop)
		}
		if int32(closeLevel) < prev.closeLevel {
			prev.closeLevel = int32(closeLevel)
		}
		th.compileTracking = true
		th.compileScopeID = prev.scope.id
		th.compileScopeFr = prev.scope.frame
		th.compileSavedTop = prev.savedTop
		th.compileCloseLvl = prev.closeLevel
	} else {
		th.compileTracking = false
		th.compileScopeID = 0
		th.compileScopeFr = 0
		th.compileSavedTop = 0
		th.compileCloseLvl = 0
	}
	return savedScope, savedTop, closeLevel
}

func (s *State) finishCompileScopeOK(cs *compileScope) bool {
	s.nCcalls = cs.savedNCcalls
	if s.collector == nil || s.closeDeferred {
		cs.popCompileTrack()
		return false
	}
	if cs.th != nil {
		savedTop := cs.savedTop
		closeLevel := cs.closeLevel
		if cs.tracking {
			savedTop = int(cs.th.compileSavedTop)
			closeLevel = int(cs.th.compileCloseLvl)
		}
		if cs.th.top > savedTop || cs.th.topScopeID > cs.savedScopeSeq || int(cs.th.topScopeFrame) > cs.savedNFrame || cs.th.hasTBCAtOrAbove(closeLevel) {
			return false
		}
		cs.popCompileTrack()
		cs.th.nny--
	}
	return true
}

func (s *State) endCompileScope(cs *compileScope, keep Value, err error, materialize bool) error {
	if err == nil && s.finishCompileScopeOK(cs) {
		return nil
	}
	return s.endCompileScopeSlow(cs, keep, err, materialize)
}

//go:noinline
func (s *State) endCompileScopeSlow(cs *compileScope, keep Value, err error, materialize bool) error {
	savedScope, savedTop, closeLevel := cs.popCompileTrack()
	s.nCcalls = cs.savedNCcalls
	if s.collector == nil || s.closeDeferred {
		return ErrStateClosed
	}
	th := cs.th
	if th != nil {
		// Only restore savedScope (advanced past any pre-existing scope closed during Read)
		// when the reader left a newly opened CloseScope active.
		if th.topScopeID > cs.savedScopeSeq || int(th.topScopeFrame) > cs.savedNFrame {
			for id := th.tbcMetaHead; id != 0; {
				node := s.closeSlotNodePtr(id)
				if node == nil || node.scopeID <= cs.savedScopeSeq {
					break
				}
				if int(node.slotIdx) < closeLevel {
					closeLevel = int(node.slotIdx)
				}
				id = node.prev
			}
			th.restoreCloseScope(savedScope)
		}
		if err == nil {
			if th.hasTBCAtOrAbove(closeLevel) {
				pin := s.pinTempValues(keep, NilValue(), NilValue())
				closeRes := th.closeAllSync(s, closeLevel, closeOK, NilValue())
				pin.unpin(s)
				if s.collector == nil || s.closeDeferred {
					return ErrStateClosed
				}
				if th.closeSelfPending {
					err = errCoroCloseSelf
				} else if closeRes.hasErr() {
					err = s.closeErrToLuaError(closeRes)
				}
			} else if th.openUpval != arena.NullRef {
				th.closeUpvals(s, closeLevel)
			}
		} else if !errors.Is(err, errCoroCloseSelf) {
			s.unwindFramesTo(th, cs.savedNFrame)
			if th.hasTBCAtOrAbove(closeLevel) {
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
					if s.collector == nil || s.closeDeferred {
						return ErrStateClosed
					}
					errVal = conv.val
					errStatus = conv.status
				}
				if th.closeSelfPending {
					err = errCoroCloseSelf
				} else {
					closeRes := th.closeAllSync(s, closeLevel, errStatus, errVal)
					if s.collector == nil || s.closeDeferred {
						return ErrStateClosed
					}
					if th.closeSelfPending {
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
				th.closeUpvals(s, closeLevel)
			}
		}
		if th.top > savedTop && (err == nil || !errors.Is(err, errCoroCloseSelf)) {
			st := th.stackSlice(s.arena)
			if end := min(th.top, len(st)); savedTop < end {
				fillNil(st[savedTop:end])
			}
			th.top = savedTop
		}
		if th.compileTracking {
			th.noteCompileScopeTop()
		}
		th.nny--
	}
	if err != nil && (materialize || cs.savedNCcalls == 0) {
		return s.materializeLuaError(err)
	}
	return err
}

func (s *State) compileText(name, src string, r io.Reader, cloneSource bool, checkMem func(int64) error, checkGC func() error) (*bytecode.Proto, error) {
	cfg := compiler.Config{
		CompatGlobal: true,
		CloneSource:  cloneSource,
		CheckMem:     checkMem,
		CheckGC:      checkGC,
		Recursion:    (*stateRecursion)(s),
	}
	if r != nil {
		return cfg.CompileReader(name, r)
	}
	return cfg.Compile(name, src)
}

// preLoadGCCheckSlow mirrors lapi.c:1125 (lua_load): check GC before parsing or undumping.
//
//go:noinline
func (s *State) preLoadGCCheckSlow() error {
	if s.gcNeedsCheck() {
		if err := s.gcStepCurValSlow(NilValue()); err != nil {
			return err
		}
		if s.isClosedOrClosing() {
			return ErrStateClosed
		}
	}
	if s.curCloseSelf() {
		return errCoroCloseSelf
	}
	return nil
}

func (s *State) loadBinaryBytes(data []byte, chunkName, mode string, env Value, hasEnv bool) (Value, error) {
	fixed := false
	if mode != "bt" && mode != "b" && mode != "tb" {
		var err error
		fixed, err = checkBinaryMode(chunkName, mode, true)
		if err != nil {
			return NilValue(), err
		}
	}
	p, err := s.undumpBytes(data, chunkName, fixed)
	if err != nil {
		return NilValue(), err
	}
	cl, err := s.loadProto(p, true, env, hasEnv)
	if err != nil {
		return NilValue(), err
	}
	return ClosureValue(cl), nil
}

//go:noinline
func (s *State) compileStringSlow(chunkName, src string, cloneSource bool) (*bytecode.Proto, error) {
	var temp tempMemTracker
	if !s.customCompiler {
		p, err := s.compileText(chunkName, src, nil, cloneSource, func(n int64) error {
			return temp.set(s, n)
		}, nil)
		temp.release(s)
		return p, err
	}
	if cloneSource {
		sameView := len(chunkName) == len(src) && unsafe.StringData(chunkName) == unsafe.StringData(src)
		need := int64(len(src))
		if !sameView {
			need += int64(len(chunkName))
		}
		if need > 0 {
			if merr := temp.add(s, need); merr != nil {
				temp.release(s)
				return nil, merr
			}
		}
		src = strings.Clone(src)
		if sameView {
			chunkName = src
		} else {
			chunkName = strings.Clone(chunkName)
		}
	}
	p, err := s.compilerFn(chunkName, src)
	temp.release(s)
	if s.isClosedOrClosing() {
		return nil, ErrStateClosed
	}
	return p, err
}

func (s *State) loadChunkString(src, chunkName, mode string, env Value, hasEnv, cloneSource bool) (Value, error) {
	if s.gcNeedsCheck() || s.curCloseSelf() {
		if err := s.preLoadGCCheckSlow(); err != nil {
			return NilValue(), err
		}
	}
	if len(src) > 0 && src[0] == 0x1b {
		return s.loadBinaryBytes(unsafe.Slice(unsafe.StringData(src), len(src)), chunkName, mode, env, hasEnv)
	}
	if mode != "t" && mode != "bt" && mode != "tb" {
		if err := checkTextMode(mode); err != nil {
			return NilValue(), err
		}
	}
	if s.customCompiler && s.compilerFn == nil {
		return NilValue(), fmt.Errorf("text compiler not configured")
	}
	if s.customCompiler || s.allocGuarded || s.nCcalls != 0 {
		return s.loadChunkStringSlow(src, chunkName, env, hasEnv, cloneSource)
	}
	p, err := s.compileText(chunkName, src, nil, cloneSource, nil, nil)
	s.nCcalls = 0
	if err != nil {
		return NilValue(), s.materializeLuaError(err)
	}
	cl, err := s.loadProto(p, true, env, hasEnv)
	if err != nil {
		return NilValue(), s.materializeLuaError(err)
	}
	return ClosureValue(cl), nil
}

//go:noinline
func (s *State) loadChunkStringSlow(src, chunkName string, env Value, hasEnv, cloneSource bool) (Value, error) {
	cs := s.beginCompileScope(s.customCompiler)
	var (
		p   *bytecode.Proto
		err error
	)
	if !s.customCompiler && s.memLimit <= 0 {
		p, err = s.compileText(chunkName, src, nil, cloneSource, nil, nil)
	} else {
		p, err = s.compileStringSlow(chunkName, src, cloneSource)
	}
	if err != nil {
		return NilValue(), s.endCompileScope(&cs, NilValue(), err, false)
	}
	cl, err := s.loadProto(p, true, env, hasEnv)
	var val Value
	if err == nil {
		val = ClosureValue(cl)
	}
	if err == nil && s.finishCompileScopeOK(&cs) {
		return val, nil
	}
	if err = s.endCompileScopeSlow(&cs, val, err, false); err != nil {
		return NilValue(), err
	}
	return val, nil
}

func (s *State) loadChunkBytes(data []byte, chunkName, mode string, env Value, hasEnv bool) (Value, error) {
	if len(data) > 0 && data[0] == 0x1b {
		if s.gcNeedsCheck() || s.curCloseSelf() {
			if err := s.preLoadGCCheckSlow(); err != nil {
				return NilValue(), err
			}
		}
		return s.loadBinaryBytes(data, chunkName, mode, env, hasEnv)
	}
	if !s.customCompiler {
		// Default compiler only reads ls.src byte-by-byte and never retains slices of it.
		src := unsafe.String(unsafe.SliceData(data), len(data))
		return s.loadChunkString(src, chunkName, mode, env, hasEnv, false)
	}
	var temp tempMemTracker
	if len(data) > 0 {
		if err := temp.add(s, int64(len(data))); err != nil {
			return NilValue(), err
		}
	}
	v, err := s.loadChunkString(string(data), chunkName, mode, env, hasEnv, false)
	temp.release(s)
	return v, err
}

func (s *State) loadChunkReader(r io.Reader, chunkName, mode string, env Value, hasEnv, stripFileHeader, cloneSource bool) (res Value, err error) {
	// Match lapi.c:1125 (lua_load): run luaC_checkGC BEFORE initializing ZIO or calling reader.
	if s.gcNeedsCheck() {
		var readerFn Value
		if lr, ok := r.(*luaFuncReader); ok {
			readerFn = lr.fn
		}
		if err := s.gcCheckWithRoots(readerFn, NilValue(), NilValue()); err != nil {
			return NilValue(), err
		}
		if s.isClosedOrClosing() {
			return NilValue(), ErrStateClosed
		}
		if s.curCloseSelf() {
			return NilValue(), errCoroCloseSelf
		}
		if lr, ok := r.(*luaFuncReader); ok {
			lr.fn = s.nativeArgSlot(0, lr.fn)
		}
	} else if s.curCloseSelf() {
		return NilValue(), errCoroCloseSelf
	}
	cs := s.beginCompileScope(true)
	defer func() {
		err = s.endCompileScope(&cs, res, err, false)
		if err != nil {
			res = NilValue()
		}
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
	lr, isLuaReader := r.(*luaFuncReader)
	if isLuaReader {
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
			roots = []Value{lr.fn}
		}
	}
	callerBR, alreadyBuf := r.(loadPeekReader)
	if !alreadyBuf {
		if merr := brTemp.addWithRoots(s, 4096, roots); merr != nil {
			return NilValue(), merr
		}
	}
	var streamReader loadPeekReader
	switch {
	case isLuaReader:
		streamReader = bufio.NewReader(r)
	case alreadyBuf:
		streamReader = &stateLoadPeekReader{
			statePeekReader: statePeekReader{br: callerBR, s: s, wrapFileErr: true},
			byteReader:      callerBR,
		}
	case isMemoryReader(r):
		streamReader = fileErrByteReader{br: bufio.NewReader(r)}
	default:
		streamReader = newBufferedCloseReader(r, s)
	}
	peek := func(n int) ([]byte, error) {
		b, perr := streamReader.Peek(n)
		if s.isClosedOrClosing() {
			return nil, ErrStateClosed
		}
		if perr != nil && !errors.Is(perr, io.EOF) {
			return nil, perr
		}
		return b, nil
	}
	var (
		firstByte byte
		hasFirst  bool
	)
	if b0, perr := peek(1); perr != nil {
		return NilValue(), perr
	} else if len(b0) == 1 {
		firstByte, hasFirst = b0[0], true
	}
	if stripFileHeader && hasFirst {
		// Strip optional UTF-8 BOM (only peek 3 bytes if byte 0 == 0xEF).
		if firstByte == 0xEF {
			needThird := true
			if streamReader.Buffered() < 2 {
				b2, perr := peek(2)
				if perr != nil {
					return NilValue(), perr
				}
				needThird = len(b2) == 2 && b2[1] == 0xBB
			}
			if needThird {
				b3, perr := peek(3)
				if perr != nil {
					return NilValue(), perr
				}
				if len(b3) == 3 && b3[0] == 0xEF && b3[1] == 0xBB && b3[2] == 0xBF {
					if _, derr := streamReader.Discard(3); derr != nil {
						return NilValue(), derr
					}
					hasFirst = false
					if b0, perr := peek(1); perr != nil {
						return NilValue(), perr
					} else if len(b0) == 1 {
						firstByte, hasFirst = b0[0], true
					}
				}
			}
		}
		// Strip optional initial '#' comment line (lauxlib.c:luaL_loadfilex).
		if hasFirst && firstByte == '#' {
			for {
				pb, perr := peek(1)
				if perr != nil {
					return NilValue(), perr
				}
				if len(pb) == 0 {
					hasFirst = false
					break
				}
				if pb[0] == '\n' {
					b2, perr := peek(2)
					if perr != nil {
						return NilValue(), perr
					}
					// Keep '\n' for text chunks so line 2 stays line 2; consume it if binary chunk follows.
					if len(b2) == 2 && b2[1] == 0x1b {
						if _, derr := streamReader.Discard(1); derr != nil {
							return NilValue(), derr
						}
						firstByte = 0x1b
					} else {
						firstByte = '\n'
					}
					break
				}
				if _, derr := streamReader.Discard(1); derr != nil {
					return NilValue(), derr
				}
			}
		}
	}
	isBin := hasFirst && firstByte == 0x1b
	checkMem := func(n int64) error {
		if s.isClosedOrClosing() {
			return ErrStateClosed
		}
		return streamTemp.setWithRoots(s, n, roots)
	}
	if isBin {
		if _, merr := checkBinaryMode(chunkName, mode, false); merr != nil {
			return NilValue(), merr
		}
		p, uerr := bytecode.UndumpReader(streamReader, checkMem)
		if s.isClosedOrClosing() {
			return NilValue(), ErrStateClosed
		}
		if uerr != nil {
			return NilValue(), wrapUndumpErr(chunkName, uerr)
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
	if err := checkTextMode(mode); err != nil {
		return NilValue(), err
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
			checkGC = func() error {
				return s.gcCheckWithRoots(r0, NilValue(), NilValue())
			}
		}
		p, err = s.compileText(chunkName, "", streamReader, cloneSource, checkMem, checkGC)
		if s.isClosedOrClosing() {
			return NilValue(), ErrStateClosed
		}
		if err != nil {
			return NilValue(), err
		}
	} else {
		// Custom host compiler registered via SetCompiler: read bounded stream and keep
		// its backing string accounted in Temporary across the host callback.
		src, rerr := s.readBoundedStream(streamReader, &streamTemp, roots)
		if s.isClosedOrClosing() {
			return NilValue(), ErrStateClosed
		}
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
		if s.isClosedOrClosing() {
			return NilValue(), ErrStateClosed
		}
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
		s.closureUpval(cl, 0).set(s, env)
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
func (s *State) optLoadMode(args []Value, idx int, reread bool, pin1 Value) (strArg, error) {
	res, err := s.optStringArg(args, idx, "bt", reread, pin1, NilValue())
	if err != nil || !res.present {
		return res, err
	}
	mode, hasB := scanLoadMode(res.str)
	if hasB {
		return strArg{gcRan: res.gcRan}, s.badArgErr(idx+1, "invalid mode")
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
	mode, err := s.optLoadMode(args, 2, gcMayHaveRun, srcVal)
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
	name, err := s.optStringArg(args, 1, defaultName, gcMayHaveRun, srcVal, mode.val)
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
	var fn Value
	if isStr {
		var pin tempPin
		if s.gcNeedsCheck() || s.allocCanFail() || s.customCompiler {
			pin = s.pinTempValues(srcVal, mode.val, name.val)
		}
		fn, err = s.loadChunkString(strSrc, chunkName, mode.str, NilValue(), false, true)
		pin.unpin(s)
	} else {
		if len(args) == 0 {
			return nil, s.typeArgErr(1, "function", NilValue(), false)
		}
		fnArg := args[0]
		if gcMayHaveRun {
			fnArg = s.nativeArgSlot(0, fnArg)
		}
		if !fnArg.IsFunction() {
			return nil, s.typeArgErr(1, "function", fnArg, true)
		}
		lr := &luaFuncReader{s: s, fn: fnArg}
		pin := s.pinTempValues(mode.val, name.val, NilValue())
		fn, err = s.loadChunkReader(lr, chunkName, mode.str, NilValue(), false, false, true)
		pin.unpin(s)
	}
	if err != nil {
		if errors.Is(err, errCoroCloseSelf) {
			return nil, err
		}
		if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
			return nil, ErrStateClosed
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
	cs := s.beginCompileScope(r != nil || s.customCompiler)
	if s.memLimit <= 0 && r == nil {
		defer func() {
			err = s.endCompileScope(&cs, NilValue(), err, true)
			if err != nil {
				proto = nil
			}
		}()
		return s.compileText(name, src, nil, false, nil, nil)
	}
	var temp tempMemTracker
	defer func() {
		temp.release(s)
		err = s.endCompileScope(&cs, NilValue(), err, true)
		if err != nil {
			proto = nil
		}
	}()
	var checkGC func() error
	if r != nil {
		checkGC = s.gcCheckAtCur
		if br, ok := r.(peekReader); ok {
			r = &statePeekReader{br: br, s: s}
		} else if !isMemoryReader(r) {
			r = &stateCloseReader{r: r, s: s}
		}
	}
	return s.compileText(name, src, r, false, func(n int64) error {
		return temp.set(s, n)
	}, checkGC)
}

// LoadChunk loads a text or binary Lua 5.5.1 chunk from raw bytes without stripping
// UTF-8 BOM or leading '#' lines (matching PUC-Rio luaL_loadbufferx), honoring optional
// LoadOptions (mode including 'B' fixed-buffer, and env; default mode is "bt").
func (s *State) LoadChunk(data []byte, chunkName string, opts ...LoadOptions) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	opt := resolveLoadOptions(opts)
	var (
		v   Value
		err error
	)
	if opt.HasEnv && opt.Env.IsGCObject() {
		envPin := s.pinTempValues(opt.Env, NilValue(), NilValue())
		v, err = s.loadChunkBytes(data, chunkName, opt.Mode, opt.Env, true)
		envPin.unpin(s)
	} else {
		v, err = s.loadChunkBytes(data, chunkName, opt.Mode, opt.Env, opt.HasEnv)
	}
	if err != nil {
		return v, s.materializeLuaError(err)
	}
	return v, nil
}

// LoadChunkString loads a text or binary Lua 5.5.1 chunk from a Go string without stripping
// UTF-8 BOM or leading '#' lines, honoring optional LoadOptions (mode including 'B', and env).
func (s *State) LoadChunkString(src, chunkName string, opts ...LoadOptions) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	opt := resolveLoadOptions(opts)
	var (
		v   Value
		err error
	)
	if opt.HasEnv && opt.Env.IsGCObject() {
		envPin := s.pinTempValues(opt.Env, NilValue(), NilValue())
		v, err = s.loadChunkString(src, chunkName, opt.Mode, opt.Env, true, false)
		envPin.unpin(s)
	} else {
		v, err = s.loadChunkString(src, chunkName, opt.Mode, opt.Env, opt.HasEnv, false)
	}
	if err != nil {
		return v, s.materializeLuaError(err)
	}
	return v, nil
}

// LoadChunkReader streams a text or binary Lua 5.5.1 chunk from r (matching PUC-Rio lua_load,
// or luaL_loadfilex when LoadOptions.StripHeader is true), honoring optional LoadOptions.
func (s *State) LoadChunkReader(r io.Reader, chunkName string, opts ...LoadOptions) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	if r == nil {
		return NilValue(), WrapFileError(fmt.Errorf("cannot read %s: nil reader", chunkName))
	}
	opt := resolveLoadOptions(opts)
	var (
		v   Value
		err error
	)
	if opt.HasEnv && opt.Env.IsGCObject() {
		envPin := s.pinTempValues(opt.Env, NilValue(), NilValue())
		v, err = s.loadChunkReader(r, chunkName, opt.Mode, opt.Env, true, opt.StripHeader, false)
		envPin.unpin(s)
	} else {
		v, err = s.loadChunkReader(r, chunkName, opt.Mode, opt.Env, opt.HasEnv, opt.StripHeader, false)
	}
	if err != nil {
		return v, s.materializeLuaError(err)
	}
	return v, nil
}

// LoadFileReader streams a Lua 5.5.1 file or stdin chunk from r, stripping an optional
// UTF-8 BOM and initial '#' comment line per PUC-Rio lauxlib.c:luaL_loadfilex.
func (s *State) LoadFileReader(r io.Reader, chunkName string, opts ...LoadOptions) (Value, error) {
	opt := resolveLoadOptions(opts)
	opt.StripHeader = true
	return s.LoadChunkReader(r, chunkName, opt)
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
		if s.isClosedOrClosing() {
			return "", "", nil, ErrStateClosed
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
	if gerr := s.gcCheckWithRoots(cnVal, NilValue(), NilValue()); gerr != nil {
		return "", "", nil, gerr
	}
	if s.isClosedOrClosing() {
		return "", "", nil, ErrStateClosed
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
func (s *State) loadOpenedFile(fname string, hasFname bool, mode string, env Value, hasEnv bool) (fn Value, displayName string, openErr error, err error) {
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
	fn, err = s.loadChunkReader(r, chunkName, mode, env, hasEnv, true, false)
	return fn, displayName, nil, err
}

// LoadFile runs luaL_loadfilex's pre-open filename interning and GC check before opening path,
// then streams it as a Lua 5.5.1 text or binary chunk (stripping UTF-8 BOM and initial '#' line),
// honoring optional LoadOptions (mode and env).
func (s *State) LoadFile(path string, opts ...LoadOptions) (Value, error) {
	if s.IsClosed() {
		return NilValue(), ErrStateClosed
	}
	opt := resolveLoadOptions(opts)
	var (
		fn          Value
		displayName string
		openErr     error
		err         error
	)
	if opt.HasEnv && opt.Env.IsGCObject() {
		envPin := s.pinTempValues(opt.Env, NilValue(), NilValue())
		fn, displayName, openErr, err = s.loadOpenedFile(path, true, opt.Mode, opt.Env, true)
		envPin.unpin(s)
	} else {
		fn, displayName, openErr, err = s.loadOpenedFile(path, true, opt.Mode, opt.Env, opt.HasEnv)
	}
	if openErr != nil {
		return NilValue(), WrapFileError(fmt.Errorf("cannot open %s: %w", displayName, openErr))
	}
	if err != nil {
		return fn, s.materializeLuaError(err)
	}
	return fn, nil
}

// loadFileChunk opens fname (or StdinReader when !hasFname) and loads it with mode,
// shared by nativeLoadFile (including dofile) and nativeSearcherLua without touching caller slots.
func (s *State) loadFileChunk(fname string, hasFname bool, mode string) (Value, Value, error) {
	fn, displayName, openErr, err := s.loadOpenedFile(fname, hasFname, mode, NilValue(), false)
	if s.isClosedOrClosing() || errors.Is(err, ErrStateClosed) {
		return NilValue(), NilValue(), ErrStateClosed
	}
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
	fname, err := s.optStringArg(args, 0, "", false, NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	mode, err := s.optLoadMode(args, 1, fname.gcRan, fname.val)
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
	// liolib.c:metameth registers the same f_gc for both __gc and __close after __index=false.
	stdFileMetaGCClose  = NativeFunc{Name: "__gc", Fn: nativeFileGCClose}
	stdFileMetaToString = NativeFunc{Name: "__tostring", Fn: nativeFileToString}
	stdIOFuncs          = [...]NativeFunc{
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

func (s *State) openIOLib() (*Table, error) {
	reg := s.registry()
	if reg == nil {
		return nil, fmt.Errorf("moelua: registry unavailable")
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)

	ioTbl, err := s.NewTable(0, 16)
	if err != nil {
		return nil, err
	}
	ioTblVal := TableValue(ioTbl)
	if err := s.PinTemp(ioTblVal); err != nil {
		return nil, err
	}
	// Match liolib.c:833 -> lapi.c:800: luaL_newlib creates the io module table and runs
	// luaC_checkGC before createmeta/createstdfile. Run before natives.checkpoint() so
	// descriptors published/reused by a finalizer cannot be rolled back.
	if err := s.GCCheckHostVal(ioTblVal); err != nil {
		return nil, err
	}

	nativesCP := s.natives.checkpoint()
	canRollbackNatives := true
	fail := func(err error) (*Table, error) {
		return nil, s.finishLibOpenErr(err, nativesCP, canRollbackNatives)
	}
	if err := s.registerStaticFuncs(ioTbl, stdIOFuncs[:]); err != nil {
		return fail(err)
	}
	if _, err := s.staticNative(&bufBoxCloseDesc); err != nil {
		return fail(err)
	}

	// Match liolib.c:createmeta: register/reuse registry["FILE*"] via normal table access.
	// Disable native rollback before newMetatable: it may invoke registry metamethods or
	// a GCCheckHostVal __gc finalizer that publishes static descriptors (or reuses
	// bufBoxCloseDesc above) into live Lua state, and registry["FILE*"] receives static
	// metamethods immediately after.
	canRollbackNatives = false
	fileMT, _, err := s.newMetatable(reg, "FILE*")
	if err != nil {
		return fail(err)
	}
	fileMTVal := TableValue(fileMT)
	if err := s.PinTemp(fileMTVal); err != nil {
		return fail(err)
	}
	if err := s.tableSetStr(fileMTVal, s.intern.tms[TMIndex], BoolValue(false)); err != nil {
		return fail(err)
	}
	gcCloseVal, err := s.staticNative(&stdFileMetaGCClose)
	if err != nil {
		return fail(err)
	}
	if err := s.tableSetStr(fileMTVal, s.intern.tms[TMGC], gcCloseVal); err != nil {
		return fail(err)
	}
	if err := s.tableSetStr(fileMTVal, s.intern.tms[TMClose], gcCloseVal); err != nil {
		return fail(err)
	}
	if err := s.setStaticFunc(fileMTVal, &stdFileMetaToString); err != nil {
		return fail(err)
	}
	fileMethods, err := s.NewTable(0, 10)
	if err != nil {
		return fail(err)
	}
	fileMethodsVal := TableValue(fileMethods)
	if err := s.PinTemp(fileMethodsVal); err != nil {
		return fail(err)
	}
	// Match liolib.c:800 -> lapi.c:800: luaL_newlibtable(meth) runs luaC_checkGC before
	// assigning fileMT.__index = fileMethods.
	if err := s.GCCheckHostVal(fileMethodsVal); err != nil {
		return fail(err)
	}
	if err := s.registerStaticFuncs(fileMethods, stdFileMethodFuncs[:]); err != nil {
		return fail(err)
	}
	if err := s.tableSetStr(fileMTVal, s.intern.tms[TMIndex], fileMethodsVal); err != nil {
		return fail(err)
	}
	fileMT.markProto(s)

	// Match liolib.c:createstdfile: each stream gets a fresh userdata sharing this State's
	// underlying stdFile buffer/mode, attaches registry["FILE*"] (luaL_setmetatable) before
	// publishing to the registry and the module.
	regVal := TableValue(reg)
	var stdUDs [3]Value
	for i, std := range [...]struct {
		regKey string
		field  string
	}{
		{ioInputKey, "stdin"},
		{ioOutputKey, "stdout"},
		{"", "stderr"},
	} {
		pf, err := s.newPreFileUD()
		if err != nil {
			return fail(err)
		}
		s.goRefs.Set(s.asUserdata(pf.ud).dataRef, s.stdFile(i))
		modVal := pf.slot
		if err := s.PinTemp(modVal); err != nil {
			return fail(err)
		}
		if std.regKey != "" {
			var pushedTh *Thread
			var pushedSlot int
			if !s.registryPlain() {
				var perr error
				pushedTh, pushedSlot, perr = s.pushCurNativeSlot(modVal)
				if perr != nil {
					return fail(perr)
				}
			}
			err = s.tableSetField(regVal, std.regKey, modVal)
			if err != nil {
				return fail(err)
			}
			if pushedTh != nil {
				modVal = popNativeSlot(s, pushedTh, pushedSlot, modVal)
			}
			if modVal != pf.slot {
				if err := s.PinTemp(modVal); err != nil {
					return fail(err)
				}
			}
		}
		if err := s.rawSetStrVal(ioTbl, std.field, modVal); err != nil {
			return fail(err)
		}
		if modVal == pf.ud {
			stdUDs[i] = pf.ud
		}
	}
	for i, ud := range stdUDs {
		s.stdRefs[i] = ud.Ref()
	}
	return ioTbl, nil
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

// fileMetaFromRegistry reads registry["FILE*"] via normal table access, matching
// luaL_setmetatable(L, LUA_FILEHANDLE) in liolib.c:newprefile.
func (s *State) fileMetaFromRegistry() (*Table, error) {
	reg := s.registry()
	if reg == nil {
		return nil, fmt.Errorf("moelua: registry unavailable")
	}
	if !reg.hasMeta() {
		if ls, ok := s.LookupString("FILE*"); ok {
			if mv := reg.RawGetStr(s, ls); mv.IsTable() {
				return s.asTable(mv), nil
			}
		}
		return nil, nil
	}
	mv, err := s.tableGetField(TableValue(reg), "FILE*")
	if err != nil {
		return nil, err
	}
	if mv.IsTable() {
		return s.asTable(mv), nil
	}
	return nil, nil
}

func (s *State) beginPreFileUDTx() (arena.ReserveTx, error) {
	if !s.allocCanFail() {
		return arena.ReserveTx{}, nil
	}
	var sizes [1]int
	sizes[0] = int(unsafe.Sizeof(Userdata{}))
	return s.beginReplaceTx(sizes[:], nil, 0, 0, 1, NilValue(), NilValue(), NilValue(), nil)
}

func (s *State) beginAttachFileTx(hasWriter bool, ownedGoBytes int64, ud Value) (arena.ReserveTx, error) {
	if !s.allocCanFail() {
		return arena.ReserveTx{}, nil
	}
	extra := safeAddInt64(luaFileStructBytes, ownedGoBytes)
	if hasWriter {
		extra = safeAddInt64(extra, 4096)
	}
	extra = safeAddInt64(extra, s.openFilesGrowMetaDelta())
	return s.beginReplaceTx(nil, nil, extra, 0, 0, ud, NilValue(), NilValue(), nil)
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

func (s *State) allocPreFileUDInTx(tx *arena.ReserveTx) (Value, error) {
	h, herr := s.goRefs.AllocInTx(tx, closedLuaFile)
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
	s.armGCCheck()
	return userdataValue(u), nil
}

func (s *State) allocPreFileUDRetry(tx *arena.ReserveTx) (Value, error) {
	v, err := s.allocPreFileUDInTx(tx)
	if err == nil || !s.hasMemResource || (tx != nil && tx.GCTried()) {
		return v, err
	}
	if tx != nil {
		tx.Release(&s.mem)
	}
	if !s.tryEmergencyGCWithRoots(NilValue(), NilValue(), NilValue(), nil) {
		return NilValue(), err
	}
	ntx, berr := s.beginPreFileUDTx()
	if berr != nil {
		return NilValue(), berr
	}
	defer ntx.Release(&s.mem)
	return s.allocPreFileUDInTx(&ntx)
}

// preFileHandle separates the newly allocated file Userdata that owns the underlying OS
// resource (lapi.c:1359) from the post-callback stack slot value that receives the
// registry["FILE*"] metatable and is handed back to Lua (lauxlib.c:330-333).
type preFileHandle struct {
	ud   Value
	slot Value
}

func (s *State) pinPreFile(pf preFileHandle) error {
	if pf.slot == pf.ud {
		return s.PinTemp(pf.ud)
	}
	return s.PinTemp(pf.ud, pf.slot)
}

func (s *State) pushCurNativeSlot(val Value) (*Thread, int, error) {
	cur := s.cur()
	if cur == nil || cur.nframe == 0 || cur.framesSlice(s.arena)[cur.nframe-1].kind != frameNative {
		return nil, 0, nil
	}
	slot, err := pushNativeSlot(s, cur, val, NilValue())
	if err != nil {
		return nil, 0, err
	}
	return cur, slot, nil
}

// newPreFileUD mirrors liolib.c:newprefile: allocates a closed file Userdata first,
// runs luaC_checkGC immediately after lua_newuserdatauv, and applies registry["FILE*"]
// (including clearing the metatable on nil) to the live native frame slot value while
// exposing the pre-created Userdata whenever a GC finalizer or registry metamethod runs.
func (s *State) newPreFileUD() (preFileHandle, error) {
	tx, err := s.beginPreFileUDTx()
	if err != nil {
		return preFileHandle{}, err
	}
	ud, err := s.allocPreFileUDRetry(&tx)
	tx.Release(&s.mem)
	if err != nil {
		return preFileHandle{}, err
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(ud); err != nil {
		s.UnpinTemp(mark)
		return preFileHandle{}, err
	}
	var pushedTh *Thread
	var pushedSlot int
	if s.gcNeedsCheck() || !s.registryPlain() {
		var perr error
		pushedTh, pushedSlot, perr = s.pushCurNativeSlot(ud)
		if perr != nil {
			s.UnpinTemp(mark)
			return preFileHandle{}, perr
		}
	}
	// Match liolib.c:201 -> lapi.c:1366: lua_newuserdatauv runs luaC_checkGC before
	// luaL_setmetatable(L, "FILE*"), before registry._IO_input/_IO_output writes, and
	// before opening any OS file or spawning a child process.
	err = s.GCCheckHostVal(ud)
	var fileMT *Table
	if err == nil {
		fileMT, err = s.fileMetaFromRegistry()
	}
	if err != nil {
		s.UnpinTemp(mark)
		return preFileHandle{}, err
	}
	slotVal := ud
	if pushedTh != nil {
		slotVal = popNativeSlot(s, pushedTh, pushedSlot, ud)
	}
	if slotVal == ud && s.asUserdata(ud).metaRef == arena.NullRef {
		if fileMT != nil {
			s.attachUserdataMeta(s.asUserdata(ud), fileMT)
		}
	} else if err := s.SetMetatableOf(slotVal, fileMT); err != nil {
		s.UnpinTemp(mark)
		return preFileHandle{}, err
	}
	s.UnpinTemp(mark)
	return preFileHandle{ud: ud, slot: slotVal}, nil
}

// newFileUD mirrors liolib.c:newfile: runs newPreFileUD and then marks the allocated
// handle as an incompletely opened file (closef != NULL, f == NULL) so io.type reports
// "file" and __gc ignores it if mode validation, accounting, or fopen fails before registerFileUD.
func (s *State) newFileUD() (preFileHandle, error) {
	pf, err := s.newPreFileUD()
	if err != nil {
		return preFileHandle{}, err
	}
	s.goRefs.Set(s.asUserdata(pf.ud).dataRef, unopenedLuaFile)
	return pf, nil
}

// registerFileUD binds a newly opened *luaFile onto a pre-created file Userdata under tx,
// closing any OS handle or killing any started child process if accounting fails.
func (s *State) registerFileUD(tx *arena.ReserveTx, ud Value, lf *luaFile) error {
	fi := &fileInner{f: lf.f, w: lf.w, cmd: lf.cmd, removePath: lf.removePath}
	if err := s.appendOpenFileInTx(tx, fi); err != nil {
		closeUnregisteredFile(lf)
		return err
	}
	extra := lf.memBytes()
	if (tx == nil || !tx.Active()) && s.allocCanFail() {
		if err := s.checkMem(extra); err != nil {
			s.openFiles[len(s.openFiles)-1] = nil
			s.openFiles = s.openFiles[:len(s.openFiles)-1]
			closeUnregisteredFile(lf)
			return err
		}
	}
	if err := s.addExtraMemInTx(tx, extra, true); err != nil {
		s.openFiles[len(s.openFiles)-1] = nil
		s.openFiles = s.openFiles[:len(s.openFiles)-1]
		closeUnregisteredFile(lf)
		return err
	}
	lf.inner = fi
	lf.cleanup = runtime.AddCleanup(lf, cleanupFileInner, fi)
	if len(s.openFiles)&63 == 0 {
		s.compactOpenFiles()
	}
	s.goRefs.Set(s.asUserdata(ud).dataRef, lf)
	return nil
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
	for i := 1; i <= 2; i++ {
		if lf := s.stdFiles[i]; lf != nil && !lf.closed {
			_ = lf.flushWriter()
		}
	}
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
	for i, lf := range s.stdFiles {
		if lf == nil {
			continue
		}
		if i >= 1 && !lf.closed {
			_ = lf.flushWriter()
		}
		if freed := lf.memBytes(); freed > 0 && !s.IsClosed() {
			s.subExtraMem(freed)
		}
		lf.r = nil
		lf.w = nil
		s.stdFiles[i] = nil
	}
}

func (s *State) asLuaFile(v Value) (*luaFile, bool) {
	return s.internalUserdataData[*luaFile](s.AsUserdata(v))
}

// testLuaFile mirrors lauxlib.c:luaL_testudata(L, idx, LUA_FILEHANDLE): verifies v is a
// userdata whose metatable rawequals registry["FILE*"] via normal registry access while
// preserving internal *luaFile payload isolation.
func (s *State) testLuaFile(v Value) (*luaFile, bool, error) {
	u := s.AsUserdata(v)
	if u == nil {
		return nil, false, nil
	}
	uMeta := s.UserdataMeta(u)
	if uMeta == nil {
		return nil, false, nil
	}
	matched, err := s.matchMetatableByName(v, uMeta, "FILE*")
	if err != nil || !matched {
		return nil, false, err
	}
	lf, ok := s.internalUserdataData[*luaFile](u)
	return lf, ok, nil
}

func (s *State) strArgText(arg strArg) string {
	if arg.val.IsString() {
		return s.strVal(arg.val)
	}
	return arg.str
}

// liveNativeArgs re-slices the active native frame's live stack for arguments
// starting at 0-based index start (preserving the caller's argument count), picking
// up stack reallocations and debug.setlocal mutations across registry callbacks.
func (s *State) liveNativeArgs(args []Value, start int) []Value {
	if start >= len(args) {
		return nil
	}
	if th, base, ok := s.argsAreCurrentFrame(args); ok {
		lo := base + start
		hi := base + len(args)
		st := th.stackSlice(s.arena)
		if lo >= base && hi <= th.top && hi <= len(st) {
			return st[lo:hi]
		}
	}
	return args[start:]
}

// setNativeSlot0 writes v into slot 0 (cf.base) of the active frameNative, growing
// the stack and raising th.top to cf.base+1 when entered with 0 arguments (matching
// liolib.c:io_close pushing IO_OUTPUT and io_lines replacing slot 1). Returns the live
// frame argument slice starting at cf.base, or nil if no native frame is active.
func (s *State) setNativeSlot0(v Value, nargs int) ([]Value, error) {
	th := s.cur()
	if th == nil || th.nframe == 0 {
		return nil, nil
	}
	frames := th.framesSlice(s.arena)
	cf := &frames[th.nframe-1]
	if cf.kind != frameNative {
		return nil, nil
	}
	wantLen := max(nargs, 1)
	if th.top < cf.base+wantLen {
		if err := s.ensureStackWithRoots(th, cf.base+wantLen+4, v, nil); err != nil {
			return nil, err
		}
		th.top = cf.base + wantLen
		th.noteStack(th.top)
	}
	st := th.stackSlice(s.arena)
	st[cf.base] = v
	return st[cf.base : cf.base+wantLen], nil
}

// checkFileArg mirrors liolib.c:tolstream/tofile for argument #1, returning whether the
// registry was plain before testLuaFile ran so callers skip redundant registryPlain checks
// and re-read live frame slots only when a registry metamethod could have run.
func (s *State) checkFileArg(v Value, fromFrame, requireOpen bool) (*luaFile, bool, error) {
	plain := s.registryPlain()
	lf, ok, err := s.testLuaFile(v)
	if err != nil {
		return nil, plain, err
	}
	if !ok {
		if !plain && fromFrame {
			v = s.nativeArgSlot(0, v)
		}
		return nil, plain, s.typeArgErr(1, "FILE*", v, true)
	}
	if requireOpen && !lf.isOpen() {
		return nil, plain, fmt.Errorf("attempt to use a closed file")
	}
	return lf, plain, nil
}

func (s *State) checkLuaFile(args []Value, requireOpen bool) (*luaFile, bool, error) {
	if len(args) == 0 {
		return nil, true, s.typeArgErr(1, "FILE*", NilValue(), false)
	}
	return s.checkFileArg(args[0], true, requireOpen)
}

var (
	setvbufModeOpts  = [...]string{"no", "full", "line"}
	seekWhenceOpts   = [...]string{"set", "cur", "end"}
	setlocaleCatOpts = [...]string{"all", "collate", "ctype", "monetary", "numeric", "time"}
)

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

func osErrReason(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err.Error()
	}
	return err.Error()
}

func fileResult(s *State, err error, filename string) ([]Value, error) {
	if err == nil {
		return []Value{BoolValue(true)}, nil
	}
	code := int64(1)
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		code = int64(errno)
	}
	var msg string
	if filename != "" {
		msg = filename + ": " + osErrReason(err)
	} else {
		msg = formatOSErr(err)
	}
	ls, ierr := s.Intern(msg)
	if ierr != nil {
		return nil, ierr
	}
	return []Value{NilValue(), StringValue(ls), IntValue(code)}, nil
}

func ioFail(s *State, err error) ([]Value, error) {
	return fileResult(s, err, "")
}

// FileResult formats an OS/file operation error using Lua 5.5.1's standard io/os return
// convention (matching PUC-Rio luaL_fileresult): [true] when err == nil, or
// [nil, msg, errno] when err != nil.
func (s *State) FileResult(err error, filename string) ([]Value, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	res, ferr := fileResult(s, err, filename)
	if ferr != nil {
		return nil, ferr
	}
	if len(res) >= 2 && res[1].IsString() {
		if gerr := s.GCCheckHostVal(res[1]); gerr != nil {
			return nil, gerr
		}
	}
	return res, nil
}

// ExecResult formats a process execution error using Lua 5.5.1's standard os.execute /
// pclose return convention (matching PUC-Rio luaL_execresult): [true, "exit", 0] on
// success, [nil, "exit"|"signal", code] for *exec.ExitError, or [nil, msg, errno] for
// OS spawn errors.
func (s *State) ExecResult(err error) ([]Value, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	res, ferr := execResult(s, err)
	if ferr != nil {
		return nil, ferr
	}
	if len(res) >= 2 && res[1].IsString() {
		if gerr := s.GCCheckHostVal(res[1]); gerr != nil {
			return nil, gerr
		}
	}
	return res, nil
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
	fnRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	modeRes, err := s.optStringArg(args, 1, "r", fnRes.gcRan, fnRes.val, NilValue())
	if err != nil {
		return nil, err
	}
	// Match liolib.c:io_open: keep pre-fetched filename and mode strings rooted across
	// newfile -> lua_newuserdatauv (luaC_checkGC) -> luaL_setmetatable("FILE*") so mode
	// validation, accounting, and fopen use the exact strings fetched before newfile.
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(fnRes.val, modeRes.val); err != nil {
		return nil, err
	}
	pf, err := s.newFileUD()
	if err != nil {
		return nil, err
	}
	if err := s.pinPreFile(pf); err != nil {
		return nil, err
	}
	mode := s.strArgText(modeRes)
	if !isValidIOMode(mode) {
		return nil, s.badArgErr(2, "invalid mode")
	}
	filename := s.strArgText(fnRes)
	hasWriter := strings.TrimSuffix(mode, "b") != "r"
	tx, err := s.beginAttachFileTx(hasWriter, int64(len(filename)), pf.ud)
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	lf, err := openFileWithMode(filename, mode)
	if err != nil {
		tx.Release(&s.mem)
		return ioFail(s, err)
	}
	if err := s.registerFileUD(&tx, pf.ud, lf); err != nil {
		return nil, err
	}
	return []Value{pf.slot}, nil
}

// openCheckFile mirrors liolib.c:opencheck: keeps the pre-fetched filename string rooted
// across newfile (lua_newuserdatauv + luaC_checkGC + registry["FILE*"]), opens the file,
// and raises on open failure.
func (s *State) openCheckFile(args []Value, mode string) (Value, error) {
	fnRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return NilValue(), err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(fnRes.val); err != nil {
		return NilValue(), err
	}
	pf, err := s.newFileUD()
	if err != nil {
		return NilValue(), err
	}
	if err := s.pinPreFile(pf); err != nil {
		return NilValue(), err
	}
	fname := s.strArgText(fnRes)
	tx, err := s.beginAttachFileTx(mode == "w", int64(len(fname)), pf.ud)
	if err != nil {
		return NilValue(), err
	}
	defer tx.Release(&s.mem)
	lf, err := openFileWithMode(fname, mode)
	if err != nil {
		return NilValue(), fmt.Errorf("cannot open file '%s' (%v)", fname, err)
	}
	if err := s.registerFileUD(&tx, pf.ud, lf); err != nil {
		return NilValue(), err
	}
	return pf.slot, nil
}

const (
	ioInputKey  = "_IO_input"
	ioOutputKey = "_IO_output"
)

// ioFile reads registry[key] via normal table access (liolib.c lua_getfield on
// LUA_REGISTRYINDEX), so the registry stays the single source of the default streams.
func (s *State) ioFile(key string) (Value, error) {
	reg := s.registry()
	if reg == nil {
		return NilValue(), fmt.Errorf("moelua: registry unavailable")
	}
	return s.tableGetFieldExposed(TableValue(reg), key)
}

// defaultIOFile mirrors liolib.c:getiofile.
func (s *State) defaultIOFile(key, what string) (*luaFile, Value, error) {
	v, err := s.ioFile(key)
	if err != nil {
		return nil, NilValue(), err
	}
	lf, ok := s.asLuaFile(v)
	if !ok || !lf.isOpen() {
		return nil, NilValue(), fmt.Errorf("default %s file is closed", what)
	}
	return lf, v, nil
}

func nativeIOClose(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 {
		v, err := s.ioFile(ioOutputKey)
		if err != nil {
			return nil, err
		}
		live, err := s.setNativeSlot0(v, 0)
		if err != nil {
			return nil, err
		}
		return nativeFileClose(s, live)
	}
	return nativeFileClose(s, args)
}

// ioSetFile mirrors liolib.c:g_iofile: optionally store a new default stream in the
// registry, then return the registry's current value.
func ioSetFile(s *State, args []Value, key, mode string) ([]Value, error) {
	if len(args) > 0 && !args[0].IsNil() {
		reg := s.registry()
		if reg == nil {
			return nil, fmt.Errorf("moelua: registry unavailable")
		}
		var f Value
		if args[0].IsString() || args[0].IsNumber() {
			var err error
			f, err = s.openCheckFile(args, mode)
			if err != nil {
				return nil, err
			}
		} else {
			_, plain, err := s.checkLuaFile(args, true)
			if err != nil {
				return nil, err
			}
			f = args[0]
			if !plain {
				f = s.nativeArgSlot(0, f)
			}
		}
		mark := s.PinTempMark()
		err := s.PinTemp(f)
		if err == nil {
			var ks *LuaString
			ks, err = s.InternKey(key)
			if err == nil {
				err = s.tableSetStrMode(TableValue(reg), ks, f, tableStrSetExposeValAndKey)
			}
		}
		s.UnpinTemp(mark)
		if err != nil {
			return nil, err
		}
	}
	v, err := s.ioFile(key)
	if err != nil {
		return nil, err
	}
	return []Value{v}, nil
}

func nativeIOInput(s *State, args []Value) ([]Value, error) {
	return ioSetFile(s, args, ioInputKey, "r")
}

func nativeIOOutput(s *State, args []Value) ([]Value, error) {
	return ioSetFile(s, args, ioOutputKey, "w")
}

func nativeIORead(s *State, args []Value) ([]Value, error) {
	plain := s.registryPlain()
	lf, in, err := s.defaultIOFile(ioInputKey, "input")
	if err != nil {
		return nil, err
	}
	fmts := args
	if !plain {
		fmts = s.liveNativeArgs(args, 0)
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(in); err != nil {
		s.UnpinTemp(mark)
		return nil, err
	}
	res, err := fileRead(s, lf, fmts, 1)
	s.UnpinTemp(mark)
	return res, err
}

func nativeIOWrite(s *State, args []Value) ([]Value, error) {
	plain := s.registryPlain()
	lf, out, err := s.defaultIOFile(ioOutputKey, "output")
	if err != nil {
		return nil, err
	}
	vals := args
	if !plain {
		vals = s.liveNativeArgs(args, 0)
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(out); err != nil {
		s.UnpinTemp(mark)
		return nil, err
	}
	res, err := fileWrite(s, lf, out, vals, 1)
	s.UnpinTemp(mark)
	return res, err
}

func nativeIOFlush(s *State, _ []Value) ([]Value, error) {
	lf, out, err := s.defaultIOFile(ioOutputKey, "output")
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(out); err != nil {
		s.UnpinTemp(mark)
		return nil, err
	}
	res, err := flushFileResult(s, lf)
	s.UnpinTemp(mark)
	return res, err
}

func nativeIOTmpfile(s *State, _ []Value) ([]Value, error) {
	pf, err := s.newFileUD()
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.pinPreFile(pf); err != nil {
		return nil, err
	}
	nameEst := int64(len(os.TempDir()) + 32)
	if runtime.GOOS == "windows" {
		nameEst *= 2 // both os.File.Name() and removePath retain the path
	}
	tx, err := s.beginAttachFileTx(true, nameEst, pf.ud)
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
	if err := s.registerFileUD(&tx, pf.ud, lf); err != nil {
		return nil, err
	}
	return []Value{pf.slot}, nil
}

func nativeIOType(s *State, args []Value) ([]Value, error) {
	v, err := s.checkAnyArg(args, 0)
	if err != nil {
		return nil, err
	}
	lf, ok, err := s.testLuaFile(v)
	if err != nil {
		return nil, err
	}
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
	if lf := s.stdFiles[0]; lf != nil && lf.customIn != nil {
		if f, ok := lf.customIn.(*os.File); ok {
			if lf.r != nil && lf.r.Buffered() > 0 {
				if _, err := f.Seek(-int64(lf.r.Buffered()), io.SeekCurrent); err == nil {
					lf.r.Reset(f)
				}
			}
			cmd.Stdin = f
		}
	} else {
		cmd.Stdin = os.Stdin
	}
	if s.out != nil {
		cmd.Stdout = s.out
	} else {
		cmd.Stdout = os.Stdout
	}
	if s.errOut == io.Discard {
		cmd.Stderr = nil
	} else if s.errOut != nil {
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
		return []Value{BoolValue(true), StringValue(str8), IntValue(0)}, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		kind, code := execExitInfo(ee)
		str9, err := s.Intern(kind)
		if err != nil {
			return nil, err
		}
		return []Value{NilValue(), StringValue(str9), IntValue(code)}, nil
	}
	return fileResult(s, err, "")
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
	progRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	modeRes, err := s.optStringArg(args, 1, "r", progRes.gcRan, progRes.val, NilValue())
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(progRes.val, modeRes.val); err != nil {
		return nil, err
	}
	pf, err := s.newPreFileUD()
	if err != nil {
		return nil, err
	}
	if err := s.pinPreFile(pf); err != nil {
		return nil, err
	}
	mode := s.strArgText(modeRes)
	if modeRes.present && !validPopenMode(mode) {
		return nil, s.badArgErr(2, "invalid mode")
	}
	prog := s.strArgText(progRes)
	pipeOwned := safeAddInt64(execCmdBaseBytes, int64(len(prog)))
	tx, err := s.beginAttachFileTx(false, pipeOwned, pf.ud)
	if err != nil {
		return nil, err
	}
	defer tx.Release(&s.mem)
	// Flush buffered output streams before spawning the child process
	// (matches Lua 5.5 liolib.c:l_popen calling fflush(NULL) before popen).
	s.flushOpenFiles()
	// Clone prog because exec.Cmd persists on luaFile across GC cycles until close/Wait.
	cmd := shellCommand(strings.Clone(prog))
	s.inheritedStdStreams(cmd)
	failPopen := func(perr error) ([]Value, error) {
		tx.Release(&s.mem)
		// Match liolib.c:296-297: l_popen failure still sets p->closef = &io_pclose with p->f = NULL.
		s.goRefs.Set(s.asUserdata(pf.ud).dataRef, unopenedLuaFile)
		return ioFail(s, perr)
	}
	var f *os.File
	if mode[0] == 'w' {
		pr, pw, perr := os.Pipe()
		if perr != nil {
			return failPopen(perr)
		}
		cmd.Stdin = pr
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			return failPopen(err)
		}
		_ = pr.Close()
		f = pw
	} else {
		pr, pw, perr := os.Pipe()
		if perr != nil {
			return failPopen(perr)
		}
		cmd.Stdout = pw
		if err = cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			return failPopen(err)
		}
		_ = pw.Close()
		f = pr
	}
	lf := &luaFile{f: f, cmd: cmd, ownedGoBytes: pipeOwned}
	if err := s.registerFileUD(&tx, pf.ud, lf); err != nil {
		return nil, err
	}
	return []Value{pf.slot}, nil
}

func nativeFileToString(s *State, args []Value) ([]Value, error) {
	lf, _, err := s.checkLuaFile(args, false)
	if err != nil {
		return nil, err
	}
	if lf.closed {
		str11, err := s.Intern("file (closed)")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(str11)}, nil
	}
	if lf.f == nil && lf.customIn == nil {
		strNull, err := s.Intern("file (0x0)")
		if err != nil {
			return nil, err
		}
		return []Value{StringValue(strNull)}, nil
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

func (s *State) finishCloseFile(fileVal Value, lf *luaFile, wantResult bool) ([]Value, error) {
	if lf.isStd {
		if !wantResult {
			return nil, nil
		}
		// Per Lua 5.5 liolib.c:io_noclose: returns exactly 2 values (fail, "cannot close standard file").
		str12, err := s.Intern("cannot close standard file")
		if err != nil {
			return nil, err
		}
		return []Value{NilValue(), StringValue(str12)}, nil
	}
	isPipe := lf.cmd != nil
	cerr := s.closeFileUD(fileVal, lf)
	if !wantResult {
		return nil, nil
	}
	if isPipe {
		return execResult(s, cerr)
	}
	if cerr != nil {
		return ioFail(s, cerr)
	}
	return []Value{BoolValue(true)}, nil
}

func (s *State) registryPlain() bool {
	reg := s.registry()
	return reg != nil && !reg.hasMeta()
}

// auxClose mirrors liolib.c:aux_close: performs tolstream (lookup #2 for close/gc, #1 for
// io.lines EOF), marks only this userdata wrapper closed (leaving shared State stdFiles and
// other aliases open), then runs the close handler's tolstream (lookup #3) before restoring
// a standard stream wrapper or closing non-std OS resources. When wantResult is false
// (f_gc / io.lines EOF), discarded return values are skipped to avoid unnecessary allocations.
func (s *State) auxClose(fileVal Value, fromFrame, wantResult bool) ([]Value, error) {
	lf, plain, err := s.checkFileArg(fileVal, fromFrame, false)
	if err != nil {
		return nil, err
	}
	if !lf.isOpen() {
		return nil, fmt.Errorf("attempt to use a closed file")
	}
	// If the registry had no metatable before the check above, no Lua callback could run
	// to alter registry["FILE*"] or stack slot 1, so the close handler's check matches.
	if plain {
		return s.finishCloseFile(fileVal, lf, wantResult)
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(fileVal); err != nil {
		return nil, err
	}
	u := s.asUserdata(fileVal)
	handle := u.dataRef
	if !handle.IsNull() && s.goRefs != nil {
		s.goRefs.Set(handle, closedLuaFile)
	}
	fileVal3 := fileVal
	if fromFrame {
		fileVal3 = s.nativeArgSlot(0, fileVal)
	}
	lf3, _, err := s.checkFileArg(fileVal3, fromFrame, false)
	if err != nil {
		if !lf.isStd {
			freed := lf.memBytes()
			_ = lf.closeFile()
			if freed > 0 {
				s.subExtraMem(freed)
			}
		}
		return nil, err
	}
	if lf.isStd {
		if fileVal3 == fileVal && !handle.IsNull() && s.goRefs != nil {
			// Per Lua 5.5 liolib.c:io_noclose: restore this wrapper before returning (fail, msg).
			s.goRefs.Set(handle, lf)
		}
		return s.finishCloseFile(fileVal, lf, wantResult)
	}
	if fileVal3 != fileVal {
		freed := lf.memBytes()
		_ = lf.closeFile()
		if freed > 0 {
			s.subExtraMem(freed)
		}
		if lf3 != nil && !lf3.closed && lf3.f != nil {
			return s.finishCloseFile(fileVal3, lf3, wantResult)
		}
	}
	return s.finishCloseFile(fileVal, lf, wantResult)
}

func nativeFileClose(s *State, args []Value) ([]Value, error) {
	lf, plain, err := s.checkLuaFile(args, true)
	if err != nil {
		return nil, err
	}
	if plain {
		return s.finishCloseFile(args[0], lf, true)
	}
	return s.auxClose(s.nativeArgSlot(0, args[0]), true, true)
}

func (s *State) isFileGCCloseVal(v Value) bool {
	if v.tag != tagStaticNative {
		return false
	}
	idx := int(v.staticNativeIdx())
	return idx > 0 && idx < len(s.natives.entries) && s.natives.entries[idx] == &stdFileMetaGCClose
}

func (s *State) tryFastFileGCClose(obj Value, u *Userdata, mt *Table) bool {
	reg := s.registry()
	if reg == nil || reg.hasMeta() {
		return false
	}
	ls, ok := s.LookupString("FILE*")
	if !ok {
		return false
	}
	existing := reg.RawGetStr(s, ls)
	if !existing.IsTable() || s.asTable(existing) != mt {
		return false
	}
	lf, ok := s.internalUserdataData[*luaFile](u)
	if !ok {
		return false
	}
	if !lf.closed && lf.f != nil && !lf.isStd {
		_ = s.closeFileUD(obj, lf)
	}
	return true
}

func nativeFileGCClose(s *State, args []Value) ([]Value, error) {
	lf, plain, err := s.checkLuaFile(args, false)
	if err != nil {
		return nil, err
	}
	if !lf.isOpen() {
		return nil, nil
	}
	if plain {
		if !lf.isStd {
			_ = s.closeFileUD(args[0], lf)
		}
		return nil, nil
	}
	if _, err := s.auxClose(s.nativeArgSlot(0, args[0]), true, false); err != nil {
		return nil, err
	}
	return nil, nil
}

func flushFileResult(s *State, lf *luaFile) ([]Value, error) {
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
	if lf.r != nil && lf.customIn == nil {
		// Synchronize the underlying fd offset with the logical reader position
		// and invalidate buffered read-ahead bytes on seekable streams (matching
		// POSIX fflush on seekable input streams). Non-seekable streams (pipes/stdin)
		// return ESPIPE/EINVAL and keep their unread buffered data intact.
		if _, err := lf.f.Seek(-int64(lf.r.Buffered()), io.SeekCurrent); err == nil {
			lf.r.Reset(lf.f)
		}
	}
	return []Value{BoolValue(true)}, nil
}

func nativeFileFlush(s *State, args []Value) ([]Value, error) {
	lf, _, err := s.checkLuaFile(args, true)
	if err != nil {
		return nil, err
	}
	return flushFileResult(s, lf)
}

func nativeFileSetvbuf(s *State, args []Value) ([]Value, error) {
	lf, _, err := s.checkLuaFile(args, true)
	if err != nil {
		return nil, err
	}
	modeIdx, err := s.checkOptionArg(args, 1, setvbufModeOpts[:])
	if err != nil {
		return nil, err
	}
	v, err := s.optIntArg(args, 2, 4096)
	if err != nil {
		return nil, err
	}
	sz := int64(4096)
	if v > 0 {
		sz = v
	}
	if lf.customIn != nil {
		if modeIdx != 0 && sz > math.MaxInt {
			if s.memLimit > 0 {
				return nil, s.memError()
			}
			return nil, s.badArgErr(3, "buffer size too large")
		}
		switch modeIdx {
		case 0:
			lf.bufMode = bufModeNo
		case 1:
			lf.bufMode = bufModeFull
		case 2:
			lf.bufMode = bufModeLine
		}
		return []Value{BoolValue(true)}, nil
	}
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
	const maxSetVBufSize = int64(math.MaxInt)
	oldSz := int64(0)
	if lf.w != nil {
		oldSz = int64(lf.w.Size())
	}
	switch modeIdx {
	case 0: // "no"
		lf.bufMode = bufModeNo
		lf.w = nil
		if oldSz > 0 {
			s.subExtraMem(oldSz)
		}
	case 1, 2: // "full", "line"
		if sz > maxSetVBufSize {
			if s.memLimit > 0 {
				return nil, s.memError()
			}
			return nil, s.badArgErr(3, "buffer size too large")
		}
		delta := sz - oldSz
		if delta > 0 && s.memLimit > 0 {
			if err := s.checkMem(delta); err != nil {
				return nil, err
			}
		}
		if modeIdx == 1 {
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
	return []Value{BoolValue(true)}, nil
}

func nativeFileSeek(s *State, args []Value) ([]Value, error) {
	lf, _, err := s.checkLuaFile(args, true)
	if err != nil {
		return nil, err
	}
	whenceIdx, err := s.optOptionArg(args, 1, "cur", seekWhenceOpts[:])
	if err != nil {
		return nil, err
	}
	offset, err := s.optIntArg(args, 2, 0)
	if err != nil {
		return nil, err
	}
	if err := lf.flushWriter(); err != nil {
		return ioFail(s, err)
	}
	if lf.customIn != nil {
		return ioFail(s, syscall.ESPIPE)
	}
	whence := io.SeekCurrent
	switch whenceIdx {
	case 0:
		whence = io.SeekStart
	case 2:
		whence = io.SeekEnd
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
// and debug.debug() so interactive command reading shares buffering with io.stdin / default
// stdin reads without being redirected when Lua code calls io.input(file)). Works even when
// LibIO has not been opened.
func (s *State) ReadStdinLine() (string, error) {
	if s == nil || s.isClosedOrClosing() {
		return "", ErrStateClosed
	}
	if lf := s.stdFile(0); lf.isOpen() {
		r, err := s.ensureFileReader(lf)
		if err != nil {
			return "", err
		}
		frag, rerr := r.ReadSlice('\n')
		if errors.Is(rerr, ErrStateClosed) || s.isClosedOrClosing() {
			return "", ErrStateClosed
		}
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
		if errors.Is(rerr, ErrStateClosed) || s.isClosedOrClosing() {
			return "", ErrStateClosed
		}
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
// `io.read` calls without draining all of stdin into memory up front. Works even when
// LibIO has not been opened.
func (s *State) StdinReader() io.Reader {
	if s == nil || s.IsClosed() {
		return bytes.NewReader(nil)
	}
	if lf := s.stdFile(0); lf.isOpen() {
		r, err := s.ensureFileReader(lf)
		if err != nil {
			return errReader{err: err}
		}
		return r
	}
	return bytes.NewReader(nil)
}

// ioReadErr wraps an OS-level I/O error (distinct from bad-argument format errors).
type ioReadErr struct{ err error }

func (e ioReadErr) Error() string { return e.err.Error() }

func wrapIOReadErr(s *State, err error) error {
	if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
		return ErrStateClosed
	}
	if isMemError(err) {
		return err
	}
	return ioReadErr{err}
}

// readLineSpill continues reading a line that overflowed bufio.Reader's buffer into b,
// returning nil, io.EOF, ErrStateClosed, a VM memory error, or the underlying I/O error.
func readLineSpill(s *State, r *bufio.Reader, firstFrag []byte, b *tempByteBuf) error {
	if merr := b.appendBytes(s, firstFrag, 8192); merr != nil {
		return merr
	}
	for {
		frag, err := r.ReadSlice('\n')
		if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
			return ErrStateClosed
		}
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
	if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
		return NilValue(), false, ErrStateClosed
	}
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
		return NilValue(), false, wrapIOReadErr(s, err)
	}
	var temp tempMemTracker
	b := tempByteBuf{
		temp:   &temp,
		maxLen: maxLuaStringLen,
	}
	defer b.release(s)
	if rerr := readLineSpill(s, r, frag, &b); rerr != nil && !errors.Is(rerr, io.EOF) {
		return NilValue(), false, wrapIOReadErr(s, rerr)
	}
	if s.isClosedOrClosing() {
		return NilValue(), false, ErrStateClosed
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
	if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
		return NilValue(), ErrStateClosed
	}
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
		return NilValue(), wrapIOReadErr(s, err)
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
		return NilValue(), wrapIOReadErr(s, rerr)
	}
	if s.isClosedOrClosing() {
		return NilValue(), ErrStateClosed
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
		if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
			return NilValue(), false, ErrStateClosed
		}
		if err != nil && !errors.Is(err, io.EOF) {
			if len(peek) > 0 {
				_, _ = r.Discard(len(peek))
			}
			return NilValue(), false, wrapIOReadErr(s, err)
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
		return NilValue(), false, wrapIOReadErr(s, rerr)
	}
	if s.isClosedOrClosing() {
		return NilValue(), false, ErrStateClosed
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

func readOneItem(s *State, lf *luaFile, fmtArg Value, argNum int) (Value, bool, error) {
	r, rerr := s.ensureFileReader(lf)
	if rerr != nil {
		return NilValue(), false, rerr
	}
	if fmtArg.IsNumber() {
		n, err := s.checkIntVal(fmtArg, argNum)
		if err != nil {
			return NilValue(), false, err
		}
		if n == 0 {
			_, err := r.Peek(1)
			if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
				return NilValue(), false, ErrStateClosed
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return NilValue(), false, nil
				}
				return NilValue(), false, wrapIOReadErr(s, err)
			}
			str13, err := s.Intern("")
			if err != nil {
				return NilValue(), false, err
			}
			return StringValue(str13), true, nil
		}
		if n < 0 {
			// Match liolib.c:559-560,580-584 + lauxlib.c:559-562: read_chars initializes a
			// luaL_Buffer before prepbuffsize rejects the wrapped size_t count.
			var box luaBufBox
			if err := box.ensureSlot(s); err != nil {
				return NilValue(), false, err
			}
			return NilValue(), false, box.fail(s, s.pushLuaErrorString("resulting string too large"))
		}
		const maxReadBytes = int64(maxLuaStringLen)
		if n > maxReadBytes {
			if s.memLimit > 0 {
				return NilValue(), false, s.memError()
			}
			var box luaBufBox
			if err := box.ensureSlot(s); err != nil {
				return NilValue(), false, err
			}
			return NilValue(), false, box.fail(s, s.pushLuaErrorString("resulting string too large"))
		}
		if s.memLimit > 0 {
			if err := s.checkMem(n + int64(luaStringHeaderSize)); err != nil {
				return NilValue(), false, err
			}
		}
		return readFixedBytes(s, r, n)
	}
	if !fmtArg.IsString() {
		return NilValue(), false, s.typeArgErr(argNum, "string", fmtArg, true)
	}
	spec := strings.TrimPrefix(s.strVal(fmtArg), "*")
	if len(spec) == 0 {
		return NilValue(), false, s.badArgErr(argNum, "invalid format")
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
		return NilValue(), false, s.badArgErr(argNum, "invalid format")
	}
}

// readLuaNumber implements exact PUC-Rio Lua 5.5 liolib.c:read_number state machine.
func readLuaNumber(s *State, r *bufio.Reader) (Value, bool, error) {
	var cur byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return NilValue(), false, wrapIOReadErr(s, err)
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
			return NilValue(), false, wrapIOReadErr(s, readErr)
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
				return NilValue(), false, wrapIOReadErr(s, readErr)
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
					return NilValue(), false, wrapIOReadErr(s, readErr)
				}
				return NilValue(), false, nil
			}
		}
	}
	if !eof {
		_ = r.UnreadByte()
	}
	if readErr != nil {
		return NilValue(), false, wrapIOReadErr(s, readErr)
	}
	if s.isClosedOrClosing() {
		return NilValue(), false, ErrStateClosed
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

func fileRead(s *State, lf *luaFile, fmts []Value, argBase int) ([]Value, error) {
	if lf.w != nil && lf.w.Buffered() > 0 {
		if err := lf.flushWriter(); err != nil {
			return ioFail(s, err)
		}
	}
	if _, err := s.ensureFileReader(lf); err != nil {
		return nil, err
	}
	if len(fmts) == 0 {
		str14, err := s.Intern("l")
		if err != nil {
			return nil, err
		}
		v, _, err := readOneItem(s, lf, StringValue(str14), argBase)
		if err != nil {
			if re, ok := err.(ioReadErr); ok {
				return ioFail(s, re.err)
			}
			return nil, err
		}
		return []Value{v}, nil
	}
	if len(fmts) == 1 {
		v, _, err := readOneItem(s, lf, fmts[0], argBase)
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
		if okRet && !s.IsClosed() {
			if written > 0 {
				fillNil(th.stackSlice(s.arena)[baseTop : baseTop+written])
			}
			th.top = savedTop
		}
	}()
	for i, f := range fmts {
		v, ok, err := readOneItem(s, lf, f, argBase+i)
		if err != nil {
			if errors.Is(err, ErrStateClosed) || s.isClosedOrClosing() {
				return nil, ErrStateClosed
			}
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

func nativeFileRead(s *State, args []Value) ([]Value, error) {
	lf, plain, err := s.checkLuaFile(args, true)
	if err != nil {
		return nil, err
	}
	fmts := args[1:]
	if !plain {
		fmts = s.liveNativeArgs(args, 1)
	}
	return fileRead(s, lf, fmts, 2)
}

func fileWrite(s *State, lf *luaFile, fileVal Value, vals []Value, argBase int) ([]Value, error) {
	var totalBytes int64
	for i, a := range vals {
		var str string
		if a.IsString() {
			str = s.strVal(a)
		} else if a.IsNumber() {
			str = s.FormatValue(a)
		} else {
			return nil, s.typeArgErr(argBase+i, "string", a, true)
		}
		var n int
		var err error
		if lf.customIn != nil {
			err = syscall.EBADF
		} else if lf.w == nil {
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
	return []Value{fileVal}, nil
}

func nativeFileWrite(s *State, args []Value) ([]Value, error) {
	lf, plain, err := s.checkLuaFile(args, true)
	if err != nil {
		return nil, err
	}
	fileVal, vals := args[0], args[1:]
	if !plain {
		if live := s.liveNativeArgs(args, 0); len(live) > 0 {
			fileVal, vals = live[0], live[1:]
		}
	}
	return fileWrite(s, lf, fileVal, vals, 2)
}

var linesIterDesc = NativeFunc{
	Name:        "io.lines_iter",
	Collectable: true,
	internal:    true,
	Fn:          nativeLinesIter,
}

func nativeLinesIter(s *State, _ []Value) ([]Value, error) {
	selfVal := s.currentNativeVal()
	if !selfVal.isDynNative() {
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
	if !ok || !lf.isOpen() {
		return nil, fmt.Errorf("file is already closed")
	}
	res, err := fileRead(s, lf, curFmts, 2)
	if err != nil {
		return nil, err
	}
	if len(res) >= 2 && res[0].IsNil() && res[1].IsString() {
		// Propagate I/O error from f:lines() iterator (files.lua:386)!
		return nil, fmt.Errorf("%s", s.strVal(res[1]))
	}
	if len(res) == 0 || res[0].IsNil() {
		if curAutoClose {
			if s.registryPlain() {
				if _, err := s.auxClose(curFileVal, false, false); err != nil {
					return nil, err
				}
			} else {
				if err := s.setNativeFrameTop(0); err != nil {
					return nil, err
				}
				live, err := s.setNativeSlot0(curFileVal, 0)
				if err != nil {
					return nil, err
				}
				if _, err := s.auxClose(live[0], true, false); err != nil {
					return nil, err
				}
			}
		}
		// Match liolib.c:656 (io_readline returns 0 values at EOF).
		return nil, nil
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
	_, plain, err := s.checkLuaFile(args, true)
	if err != nil {
		return nil, err
	}
	live := args
	if !plain {
		live = s.liveNativeArgs(args, 0)
	}
	if len(live)-1 > 250 {
		return nil, s.badArgErr(252, "too many arguments")
	}
	return makeLinesIter(s, live[0], live[1:], false)
}

func nativeIOLines(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		nargs := len(args)
		if nargs == 0 {
			// Match liolib.c:390: push nil into slot 1 BEFORE reading registry._IO_input so
			// registry __index callbacks observe slot 1 == nil via debug.getlocal(2, 1).
			if _, err := s.setNativeSlot0(NilValue(), 0); err != nil {
				return nil, err
			}
			nargs = 1
		}
		in, err := s.ioFile(ioInputKey)
		if err != nil {
			return nil, err
		}
		live, err := s.setNativeSlot0(in, nargs)
		if err != nil {
			return nil, err
		}
		return nativeFileLines(s, live)
	}
	// Match liolib.c:398-403: opencheck opens the file and places it in slot 1 before
	// aux_lines checks MAXARGLINE (250) and builds the closure; if aux_lines fails, the
	// open handle is left to normal __gc / State.Close cleanup rather than closed eagerly.
	ud, err := s.openCheckFile(args, "r")
	if err != nil {
		return nil, err
	}
	live, err := s.setNativeSlot0(ud, len(args))
	if err != nil {
		return nil, err
	}
	fmts := args[1:]
	if live != nil {
		fmts = live[1:]
	}
	if len(fmts) > 250 {
		return nil, s.badArgErr(252, "too many arguments")
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(ud); err != nil {
		s.UnpinTemp(mark)
		return nil, err
	}
	res, err := makeLinesIter(s, ud, fmts, true)
	s.UnpinTemp(mark)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// --- os library ---

func (s *State) initOSLib() (*Table, error) {
	osTbl, err := s.NewTable(0, 12)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(TableValue(osTbl)); err != nil {
		return nil, err
	}
	if err := s.registerStaticFuncs(osTbl, stdOSFuncs[:]); err != nil {
		return nil, err
	}
	return osTbl, nil
}

func nativeOSTime(s *State, args []Value) ([]Value, error) {
	if len(args) == 0 || args[0].IsNil() {
		return []Value{IntValue(time.Now().Unix())}, nil
	}
	tblVal, err := s.checkTypeArg(args, 0, TypeTable)
	if err != nil {
		return nil, err
	}
	readField := func(name string) (Value, error) {
		return s.tableGetField(tblVal, name)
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
		iv, ok := s.ToInteger(v)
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
		if err := s.tableSetField(tblVal, nf.name, nf.val); err != nil {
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
	t1, err := s.checkIntArg(args, 0)
	if err != nil {
		return nil, err
	}
	t2, err := s.checkIntArg(args, 1)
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
	fmtRes, err := s.optStringArg(args, 0, "%c", false, NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	fmtStr := fmtRes.str
	tm := time.Now()
	if len(args) >= 2 && !args[1].IsNil() {
		sec, err := s.checkIntArg(args, 1)
		if err != nil {
			return nil, err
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
		if err := tbl.RawSetStr(s, str16, IntValue(int64(tm.Year()))); err != nil {
			return nil, err
		}
		str17, err := s.Intern("month")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str17, IntValue(int64(tm.Month()))); err != nil {
			return nil, err
		}
		str18, err := s.Intern("day")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str18, IntValue(int64(tm.Day()))); err != nil {
			return nil, err
		}
		str19, err := s.Intern("hour")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str19, IntValue(int64(tm.Hour()))); err != nil {
			return nil, err
		}
		str20, err := s.Intern("min")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str20, IntValue(int64(tm.Minute()))); err != nil {
			return nil, err
		}
		str21, err := s.Intern("sec")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str21, IntValue(int64(tm.Second()))); err != nil {
			return nil, err
		}
		str22, err := s.Intern("wday")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str22, IntValue(int64(tm.Weekday())+1)); err != nil {
			return nil, err
		}
		str23, err := s.Intern("yday")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str23, IntValue(int64(tm.YearDay()))); err != nil {
			return nil, err
		}
		str24, err := s.Intern("isdst")
		if err != nil {
			return nil, err
		}
		if err := tbl.RawSetStr(s, str24, BoolValue(tm.IsDST())); err != nil {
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
			return nil, s.badArgErr(1, "invalid conversion specifier '%'")
		}
		spec := fmtStr[i]
		// Support POSIX/C99 two-character %E / %O modifiers (loslib.c:LUA_STRFTIMEOPTIONS).
		if spec == 'E' || spec == 'O' {
			if i+1 >= len(fmtStr) {
				return nil, s.badArgErr(1, fmt.Sprintf("invalid conversion specifier '%%%c'", spec))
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
				return nil, s.badArgErr(1, fmt.Sprintf("invalid conversion specifier '%%%c%c'", spec, next))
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
			return nil, s.badArgErr(1, fmt.Sprintf("invalid conversion specifier '%%%c'", fmtStr[i]))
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
	key, err := s.checkStringArg(args, 0)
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
	fname, err := s.checkStringArg(args, 0)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(fname); err != nil {
		return ioFail(s, err)
	}
	return []Value{BoolValue(true)}, nil
}

func nativeOSRename(s *State, args []Value) ([]Value, error) {
	oldName, err := s.checkStringArg(args, 0)
	if err != nil {
		return nil, err
	}
	newName, err := s.checkStringArg(args, 1)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(oldName, newName); err != nil {
		return ioFail(s, err)
	}
	return []Value{BoolValue(true)}, nil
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
	locRes, err := s.optStringArg(args, 0, "", false, NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	if _, err := s.optOptionArg(args, 1, "all", setlocaleCatOpts[:]); err != nil {
		return nil, err
	}
	if locRes.present {
		loc := locRes.str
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
	cmdRes, err := s.optStringArg(args, 0, "", false, NilValue(), NilValue())
	if err != nil {
		return nil, err
	}
	if !cmdRes.present {
		return []Value{BoolValue(true)}, nil
	}
	cmd := shellCommand(cmdRes.str)
	s.inheritedStdStreams(cmd)
	s.childExecDepth.Add(1)
	defer s.childExecDepth.Add(-1)
	err = cmd.Run()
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
			i, err := s.checkIntArg(args, 0)
			if err != nil {
				return nil, err
			}
			code = int(i)
		}
	}
	s.flushOpenFiles()
	if len(args) >= 2 && !args[1].IsFalsy() {
		s.finishClose()
	}
	os.Exit(code)
	return nil, nil
}

// --- package library & require ---

func (s *State) stdRequirePkg(reqVal Value) (*Table, Value, bool) {
	if !reqVal.isDynNative() {
		return nil, NilValue(), false
	}
	an := s.asArenaNative(reqVal)
	if an.hdr.Flags&natFlagStdRequire == 0 {
		return nil, NilValue(), false
	}
	uv, ok := an.getUpval(s.arena, 0)
	if !ok || !uv.IsTable() {
		return nil, NilValue(), false
	}
	return s.asTable(uv), uv, true
}

// activePackageTable resolves the active package table via raw reads (preferring
// _G.require's package upvalue, then _G.package, then registry._LOADED.package) without
// holding a strong GC root or invoking Lua metamethods.
func (s *State) activePackageTable() *Table {
	if env := s.GlobalEnv(); env != nil {
		if reqKey, ok := s.LookupString("require"); ok {
			if pkg, _, ok := s.stdRequirePkg(env.RawGetStr(s, reqKey)); ok {
				return pkg
			}
		}
		if pkgKey, ok := s.LookupString("package"); ok {
			if pv := env.RawGetStr(s, pkgKey); pv.IsTable() {
				if pkg := s.asTable(pv); pkg.isStdPkg() {
					return pkg
				}
			}
		}
	}
	if reg := s.registry(); reg != nil {
		if loadedKey, ok := s.LookupString("_LOADED"); ok {
			if lv := reg.RawGetStr(s, loadedKey); lv.IsTable() {
				if pkgKey, ok := s.LookupString("package"); ok {
					if pv := s.asTable(lv).RawGetStr(s, pkgKey); pv.IsTable() {
						if pkg := s.asTable(pv); pkg.isStdPkg() {
							return pkg
						}
					}
				}
			}
		}
	}
	return nil
}

// resolvePackageTable resolves the package table used by AddFS / AddSearcher via normal
// metamethod-aware table access: prefers _G.require's first upvalue (matching loadlib.c:618
// findloader), falling back to a genuine stdlib package table in _G.package or
// registry._LOADED.package without retaining any strong GC root.
func (s *State) resolvePackageTable() (*Table, Value, error) {
	if envVal := s.globalEnvValue(); !envVal.IsNil() {
		eMark := s.PinTempMark()
		if err := s.PinTemp(envVal); err != nil {
			s.UnpinTemp(eMark)
			return nil, NilValue(), err
		}
		reqVal, err := s.tableGetFieldNoAllocMiss(envVal, "require")
		if err != nil {
			s.UnpinTemp(eMark)
			return nil, NilValue(), err
		}
		if pkg, pkgVal, ok := s.stdRequirePkg(reqVal); ok {
			s.UnpinTemp(eMark)
			return pkg, pkgVal, nil
		}
		gv, err := s.tableGetFieldNoAllocMiss(envVal, "package")
		s.UnpinTemp(eMark)
		if err != nil {
			return nil, NilValue(), err
		}
		if gv.IsTable() {
			if pkg := s.asTable(gv); pkg.isStdPkg() {
				return pkg, gv, nil
			}
		}
	}
	if reg := s.registry(); reg != nil {
		loadedVal, err := s.tableGetFieldNoAllocMiss(TableValue(reg), "_LOADED")
		if err != nil {
			return nil, NilValue(), err
		}
		if !loadedVal.IsNil() {
			lMark := s.PinTempMark()
			if err := s.PinTemp(loadedVal); err != nil {
				s.UnpinTemp(lMark)
				return nil, NilValue(), err
			}
			lv, err := s.tableGetFieldNoAllocMiss(loadedVal, "package")
			s.UnpinTemp(lMark)
			if err != nil {
				return nil, NilValue(), err
			}
			if lv.IsTable() {
				if pkg := s.asTable(lv); pkg.isStdPkg() {
					return pkg, lv, nil
				}
			}
		}
	}
	return nil, NilValue(), nil
}

func (s *State) currentPkgVal() Value {
	if v, ok := s.CurrentUpvalue(0); ok {
		return v
	}
	if pkg := s.activePackageTable(); pkg != nil {
		return TableValue(pkg)
	}
	return NilValue()
}

func (s *State) pkgField(name string) (Value, error) {
	return s.tableGetField(s.currentPkgVal(), name)
}

func (s *State) registryField(name string) (Value, error) {
	return s.tableGetField(TableValue(s.registry()), name)
}

func nativeSearcherPreload(s *State, args []Value) ([]Value, error) {
	res, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	key := s.asString(res.val)
	name := res.str
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(res.val); err != nil {
		return nil, err
	}
	preloadVal, err := s.registryField("_PRELOAD")
	if err != nil {
		return nil, err
	}
	v, err := s.tableGetStr(preloadVal, key)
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

// pkgSearchPathField fetches package[field] ("path" or "cpath") via normal table access
// and pins any returned Lua string into the caller's active PinTemp scope so borrowed
// Arena/external string bytes stay live across emergency GC and FS callbacks.
func (s *State) pkgSearchPathField(field string, optional bool) (string, error) {
	pv, err := s.pkgField(field)
	if err != nil {
		return "", err
	}
	if pv.IsString() {
		if err := s.PinTemp(pv); err != nil {
			return "", err
		}
		return s.strVal(pv), nil
	}
	if optional {
		return defaultLuaPath, nil
	}
	if pv.IsNumber() {
		return s.FormatValue(pv), nil
	}
	return "", fmt.Errorf("'package.%s' must be a string", field)
}

func nativeSearcherLua(s *State, args []Value) ([]Value, error) {
	nameRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(nameRes.val); err != nil {
		return nil, err
	}
	pathStr, err := s.pkgSearchPathField("path", false)
	if err != nil {
		return nil, err
	}
	name := s.strArgText(nameRes)
	fname, errmsg, err := s.searchPath(name, pathStr, ".", string(filepath.Separator))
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
	nameRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(nameRes.val); err != nil {
		return nil, err
	}
	cpathStr, err := s.pkgSearchPathField("cpath", false)
	if err != nil {
		return nil, err
	}
	name := s.strArgText(nameRes)
	fname, errmsg, err := s.searchPath(name, cpathStr, ".", string(filepath.Separator))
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
	nameRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	dot := strings.IndexByte(nameRes.str, '.')
	if dot < 0 {
		return nil, nil // root module: nothing to do (matching loadlib.c:searcher_Croot)
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(nameRes.val); err != nil {
		return nil, err
	}
	cpathStr, err := s.pkgSearchPathField("cpath", false)
	if err != nil {
		return nil, err
	}
	name := s.strArgText(nameRes)
	root := name[:dot]
	fname, errmsg, err := s.searchPath(root, cpathStr, ".", string(filepath.Separator))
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

type requireTempStack struct {
	th            *Thread
	frameBase     int
	savedTop      int
	inNativeFrame bool
}

func (r requireTempStack) restore(s *State) {
	if !r.inNativeFrame {
		stSlice := r.th.stackSlice(s.arena)
		if end := min(max(r.th.top, r.frameBase+8), len(stSlice)); r.frameBase < end {
			fillNil(stSlice[r.frameBase:end])
		}
		r.th.top = r.savedTop
	}
}

func nativeRequire(s *State, args []Value) ([]Value, error) {
	nameRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	name := nameRes.str
	key := s.asString(nameRes.val)
	if nul := strings.IndexByte(name, 0); nul >= 0 {
		// Match loadlib.c:651 (luaL_checkstring): LOADED lookups/writes, searchers,
		// and not-found diagnostics use the C-string prefix while slot 1 stays raw.
		name = name[:nul]
		key = nil
	}
	th := s.cur()
	// Fast path for cached require hits on a plain registry + plain _LOADED table
	// (skipping 6-slot stack setup/teardown while still exposing slots 1..2 to return hooks).
	if s.registryPlain() {
		if loadedVal, lerr := s.tableGetFieldNoAllocMiss(TableValue(s.registry()), "_LOADED"); lerr == nil && loadedVal.IsTable() && !s.asTable(loadedVal).hasMeta() {
			lk := key
			if lk == nil {
				lk, _ = s.LookupString(name)
			}
			if lk != nil {
				if existing := s.asTable(loadedVal).RawGetStr(s, lk); !existing.IsFalsy() {
					if th.hookMask&HookMaskRet != 0 && !th.inHook && !th.suppressHook &&
						th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative {
						frameBase := th.framesSlice(s.arena)[th.nframe-1].base
						if err := s.ensureStackWithRoots(th, frameBase+3, nameRes.val, []Value{loadedVal, existing}); err != nil {
							return nil, err
						}
						stSlice := th.stackSlice(s.arena)
						stSlice[frameBase] = nameRes.val
						stSlice[frameBase+1] = loadedVal
						if end := min(th.top, len(stSlice)); frameBase+2 < end {
							fillNil(stSlice[frameBase+2 : end])
						}
						th.top = frameBase + 2
					}
					return []Value{existing}, nil
				}
			}
		}
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(nameRes.val); err != nil {
		return nil, err
	}
	if key == nil {
		kls, kerr := s.InternKey(name)
		if kerr != nil {
			return nil, kerr
		}
		key = kls
		if err := s.PinTemp(StringValue(key)); err != nil {
			return nil, err
		}
	}
	// Mirror PUC-Rio loadlib.c:618-677 (ll_require + findloader) & lauxlib.c:658-680:
	//   slot 1 (frameBase+0): module name (lua_settop(L, 1))
	//   slot 2 (frameBase+1): registry._LOADED
	//   slot 3 (frameBase+2): package.searchers
	//   slot 4 (frameBase+3): luaBufBox (light-userdata placeholder -> full _UBOX* TBC userdata)
	//   slot 5 (frameBase+4): loader data (extra) — mutable via debug.setlocal(2, 5, ...)
	savedTop := th.top
	inNativeFrame := th.nframe > 0 && th.framesSlice(s.arena)[th.nframe-1].kind == frameNative
	var frameBase int
	if inNativeFrame {
		frameBase = th.framesSlice(s.arena)[th.nframe-1].base
		if err := s.ensureStackWithRoots(th, frameBase+8, nameRes.val, nil); err != nil {
			return nil, err
		}
		stSlice := th.stackSlice(s.arena)
		stSlice[frameBase] = nameRes.val
		if end := min(th.top, len(stSlice)); frameBase+1 < end {
			fillNil(stSlice[frameBase+1 : end])
		}
		th.top = frameBase + 1
	} else {
		frameBase = s.luaFrameTop(th)
		if err := s.ensureStackWithRoots(th, frameBase+8, nameRes.val, nil); err != nil {
			return nil, err
		}
		th.stackSlice(s.arena)[frameBase] = nameRes.val
		th.top = frameBase + 1
	}
	tempArea := requireTempStack{
		th:            th,
		frameBase:     frameBase,
		savedTop:      savedTop,
		inNativeFrame: inNativeFrame,
	}
	loadedVal, err := s.tableGetFieldExposed(TableValue(s.registry()), "_LOADED")
	if err != nil {
		return nil, err
	}
	if err := s.ensureStackWithRoots(th, frameBase+8, loadedVal, nil); err != nil {
		return nil, err
	}
	th.stackSlice(s.arena)[frameBase+1] = loadedVal
	th.top = frameBase + 2
	existing, err := s.tableGetStrExposed(loadedVal, key)
	if err != nil {
		return nil, err
	}
	if !existing.IsFalsy() {
		tempArea.restore(s)
		return []Value{existing}, nil
	}
	sv, err := s.tableGetFieldExposed(s.currentPkgVal(), "searchers")
	if err != nil {
		return nil, err
	}
	// Match loadlib.c:621-624: leave package.searchers live at slot 3 before type-checking
	// so xpcall handlers and luaL_where GC callbacks observe the actual field value.
	if err := s.ensureStackWithRoots(th, frameBase+8, sv, nil); err != nil {
		return nil, err
	}
	th.stackSlice(s.arena)[frameBase+2] = sv
	th.top = frameBase + 3
	th.noteStack(th.top)
	if !sv.IsTable() {
		if inNativeFrame {
			return nil, s.finishLuaError("'package.searchers' must be a table", errPushFrame, nativeArgErr{})
		}
		tempArea.restore(s)
		return nil, s.finishLuaError("'package.searchers' must be a table", errReturnOnly, nativeArgErr{})
	}
	// Match loadlib.c:625-626 + lauxlib.c:658-680: initialize a real luaL_Buffer at slot 4
	// (frameBase+3), starting as a light-userdata placeholder and spilling to a full _UBOX*
	// TBC userdata once diagnostic bytes exceed LUAL_BUFFERSIZE (1024 B).
	var box luaBufBox
	if err := box.ensureSlot(s); err != nil {
		return nil, err
	}
	var stackBuf [luastdlib.LuaBufferSize]byte
	errBuf := append(stackBuf[:0], '\n', '\t')
	var loader, extra Value
	for i := int64(1); ; i++ {
		searchersVal := th.stackSlice(s.arena)[frameBase+2]
		if !searchersVal.IsTable() {
			return nil, box.fail(s, fmt.Errorf("'package.searchers' must be a table"))
		}
		searcher := s.asTable(searchersVal).RawGetInt(s, i)
		if searcher.IsNil() {
			// Match loadlib.c:631-633 + lauxlib.c:624-645: finalize msg via luaL_pushresult
			// (synchronously closing any boxed _UBOX* with the result string at slot 5 and
			// leaving the finalized result at slot 4) before raising the not-found error.
			errBuf = errBuf[:len(errBuf)-2]
			resVal, ferr := box.finishBytes(s, errBuf)
			if ferr != nil {
				tempArea.restore(s)
				return nil, ferr
			}
			if inNativeFrame {
				if _, perr := pushNativeSlot(s, th, resVal, NilValue()); perr != nil {
					return nil, perr
				}
			}
			var diag string
			if resVal.IsString() {
				diag = cStringPrefix(s.strVal(resVal))
			} else if resVal.IsNumber() {
				diag = s.FormatValue(resVal)
				ds, derr := s.InternKey(diag)
				if derr != nil {
					tempArea.restore(s)
					return nil, derr
				}
				if inNativeFrame {
					th.stackSlice(s.arena)[frameBase+3] = StringValue(ds)
				}
			} else {
				diag = "(null)"
			}
			errMsg := "module '" + name + "' not found:" + diag
			if inNativeFrame {
				return nil, s.finishLuaError(errMsg, errPushFrame, nativeArgErr{})
			}
			tempArea.restore(s)
			return nil, s.finishLuaError(errMsg, errReturnOnly, nativeArgErr{})
		}
		searcherArg := StringValue(key)
		if s.gcNeedsCheck() {
			// Match loadlib.c:635 (lua_pushstring -> luaC_checkGC) with [searcher, name]
			// live at slots 5..6 before lua_call(L, 1, 2).
			if err := th.ensureStackWithRoots2(s, frameBase+7, searcher, searcherArg, nil); err != nil {
				return nil, box.fail(s, err)
			}
			st := th.stackSlice(s.arena)
			st[frameBase+4] = searcher
			st[frameBase+5] = searcherArg
			th.top = frameBase + 6
			th.noteStack(th.top)
			gerr := s.runNativeSlotGC(NilValue(), false)
			searcherArg = popNativeSlot(s, th, frameBase+5, searcherArg)
			searcher = popNativeSlot(s, th, frameBase+4, searcher)
			if gerr != nil {
				return nil, box.fail(s, gerr)
			}
		} else {
			s.clearGCCheckArmed()
		}
		res, err := s.callUnprotected(searcher, searcherArg)
		if err != nil {
			return nil, box.fail(s, err)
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
			msgVal := res[0]
			var smsg string
			if msgVal.IsString() {
				smsg = s.strVal(msgVal)
			} else {
				// Match loadlib.c:635-643 + lauxlib.c:663-671 (luaL_addvalue -> lua_tolstring):
				// convert numeric diagnostic to a Lua string on stack, run luaC_checkGC, and
				// observe any debug.setlocal replacement before growing the diagnostic buffer.
				var cerr error
				smsg, msgVal, _, cerr = s.coerceValStringRooted(msgVal, NilValue())
				if cerr != nil {
					return nil, box.fail(s, cerr)
				}
			}
			// Keep msgVal rooted via box.prepareAddValue across any UBox spill / emergency GC.
			if nb, perr := box.prepareAddValue(s, len(errBuf), len(smsg), NilValue(), msgVal); perr != nil {
				return nil, box.fail(s, perr)
			} else if nb != nil {
				errBuf = adoptLuaBuf(errBuf, nb)
			}
			if msgVal.IsString() {
				smsg = s.strVal(msgVal)
			}
			errBuf = append(errBuf, smsg...)
			if nb, perr := box.prepare(s, len(errBuf), 2, NilValue(), NilValue()); perr != nil {
				return nil, box.fail(s, perr)
			} else if nb != nil {
				errBuf = adoptLuaBuf(errBuf, nb)
			}
			errBuf = append(errBuf, '\n', '\t')
		}
	}
	// Release transient scratch bytes while keeping slot 4 (light placeholder or _UBOX* TBC
	// userdata) live on the stack through loader execution and native return.
	box.freeScratchBuf(s)
	if err := s.ensureStackWithRoots(th, frameBase+8, loader, []Value{extra}); err != nil {
		return nil, box.fail(s, err)
	}
	stSlice := th.stackSlice(s.arena)
	stSlice[frameBase+4] = extra
	th.top = frameBase + 5
	res, err := s.callUnprotected(loader, stSlice[frameBase], extra)
	if err != nil {
		return nil, box.fail(s, err)
	}
	if len(res) > 0 && !res[0].IsNil() {
		if err := s.ensureStackWithRoots(th, frameBase+8, res[0], nil); err != nil {
			return nil, box.fail(s, err)
		}
		stSlice = th.stackSlice(s.arena)
		stSlice[frameBase+5] = res[0]
		th.top = frameBase + 6
		if err := s.tableSetStrMode(stSlice[frameBase+1], key, res[0], tableStrSetExposeKey); err != nil {
			return nil, box.fail(s, err)
		}
		popNativeSlot(s, th, frameBase+5, res[0])
	}
	finalVal, err := s.tableGetStrExposed(th.stackSlice(s.arena)[frameBase+1], key)
	if err != nil {
		return nil, box.fail(s, err)
	}
	if finalVal.IsNil() {
		if err := s.ensureStackWithRoots(th, frameBase+8, NilValue(), nil); err != nil {
			return nil, box.fail(s, err)
		}
		stSlice = th.stackSlice(s.arena)
		stSlice[frameBase+5] = BoolValue(true)
		stSlice[frameBase+6] = BoolValue(true)
		th.top = frameBase + 7
		if err := s.tableSetStrMode(stSlice[frameBase+1], key, BoolValue(true), tableStrSetExposeKey); err != nil {
			return nil, box.fail(s, err)
		}
		popNativeSlot(s, th, frameBase+6, NilValue())
		finalVal = popNativeSlot(s, th, frameBase+5, BoolValue(true))
	}
	finalExtra := popNativeSlot(s, th, frameBase+4, extra)
	if !inNativeFrame {
		box.release(s)
		tempArea.restore(s)
	}
	// Leave slots 1..4 live with th.top == frameBase+4 so finishNativeReturnHook /
	// startNativeReturnTBC places [finalVal, finalExtra] at slots 5..6 (ftransfer=5, ntransfer=2).
	return []Value{finalVal, finalExtra}, nil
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
	nameRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	pathRes, err := s.checkStringArgRes(args, 1)
	if err != nil {
		return nil, err
	}
	sepRes, err := s.optStringArg(args, 2, ".", nameRes.gcRan || pathRes.gcRan, nameRes.val, pathRes.val)
	if err != nil {
		return nil, err
	}
	repRes, err := s.optStringArg(args, 3, string(filepath.Separator), nameRes.gcRan || pathRes.gcRan || sepRes.gcRan, nameRes.val, pathRes.val)
	if err != nil {
		return nil, err
	}
	fname, errmsg, err := s.searchPath(s.strVal(s.LiveArg(args, 0)), s.strVal(s.LiveArg(args, 1)), sepRes.str, repRes.str)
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
	if _, err := s.checkStringArg(args, 0); err != nil {
		return nil, err
	}
	if _, err := s.checkStringArg(args, 1); err != nil {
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

var (
	errPackageNotOpened         = errors.New("moelua: package library is not opened")
	errPackageSearchersNotTable = errors.New("moelua: package.searchers must be a table")
)

func (s *State) packageSearchersTable() (pkgVal Value, st *Table, stVal Value, err error) {
	pkg, pkgVal, err := s.resolvePackageTable()
	if err != nil {
		return NilValue(), nil, NilValue(), err
	}
	if pkg == nil {
		return NilValue(), nil, NilValue(), errPackageNotOpened
	}
	mark := s.PinTempMark()
	if err := s.PinTemp(pkgVal); err != nil {
		s.UnpinTemp(mark)
		return NilValue(), nil, NilValue(), err
	}
	sv, err := s.tableGetFieldNoAllocMiss(pkgVal, "searchers")
	s.UnpinTemp(mark)
	if err != nil {
		return NilValue(), nil, NilValue(), err
	}
	if !sv.IsTable() {
		return NilValue(), nil, NilValue(), errPackageSearchersNotTable
	}
	return pkgVal, s.asTable(sv), sv, nil
}

func (s *State) isFSSearcher(v Value) bool {
	return v.isDynNative() && s.asArenaNative(v).hdr.Flags&natFlagFSSearcher != 0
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
	b := s.enterHostBoundary()
	if err := s.addFS(fsys); err != nil {
		if err == errPackageNotOpened || err == errPackageSearchersNotTable {
			b.restore()
			return err
		}
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

func (s *State) addFS(fsys fs.FS) error {
	pkgVal, st, stVal, err := s.packageSearchersTable()
	if err != nil {
		return err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(pkgVal, stVal); err != nil {
		return err
	}
	searcher, err := s.NewNativeWithUpvals(&NativeFunc{
		Name:        "searcher_fs",
		Collectable: true,
		Fn: func(s *State, args []Value) ([]Value, error) {
			return searchFSModule(s, fsys, args)
		},
	}, []Value{pkgVal})
	if err != nil {
		return err
	}
	s.asArenaNative(searcher).hdr.Flags |= natFlagFSSearcher
	if err := s.PinTemp(searcher); err != nil {
		return err
	}
	n := st.Len(s)
	pos := int64(2)
	for pos <= n && s.isFSSearcher(st.RawGetInt(s, pos)) {
		pos++
	}
	if pos > n+1 {
		pos = n + 1
	}
	// Best-effort rollback on shift/insert failure: ignore secondary rollback errors
	// so the caller receives the primary error that triggered the rollback.
	rollback := func(from int64) {
		for j := from; j < n; j++ {
			_ = st.RawSetInt(s, j+1, st.RawGetInt(s, j+2))
		}
		_ = st.RawSetInt(s, n+1, NilValue())
	}
	// Grow slot n+1 first; if allocation fails under memLimit, abort before overwriting any
	// existing searcher slot and roll back any shifted slots cleanly.
	if pos <= n {
		if err := st.RawSetInt(s, n+1, st.RawGetInt(s, n)); err != nil {
			return err
		}
		for i := n - 1; i >= pos; i-- {
			if err := st.RawSetInt(s, i+1, st.RawGetInt(s, i)); err != nil {
				rollback(i + 1)
				return err
			}
		}
	}
	if err := st.RawSetInt(s, pos, searcher); err != nil {
		if pos <= n {
			rollback(pos)
		}
		return err
	}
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
	b := s.enterHostBoundary()
	if err := s.addSearcher(fn); err != nil {
		if err == errPackageNotOpened || err == errPackageSearchersNotTable {
			b.restore()
			return err
		}
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

func (s *State) addSearcher(fn *NativeFunc) error {
	_, st, stVal, err := s.packageSearchersTable()
	if err != nil {
		return err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(stVal); err != nil {
		return err
	}
	v, err := s.NewNative(fn)
	if err != nil {
		return err
	}
	if err := s.PinTemp(v); err != nil {
		return err
	}
	return st.RawSetInt(s, st.Len(s)+1, v)
}

func searchFSModule(s *State, fsys fs.FS, args []Value) ([]Value, error) {
	nameRes, err := s.checkStringArgRes(args, 0)
	if err != nil {
		return nil, err
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if err := s.PinTemp(nameRes.val); err != nil {
		return nil, err
	}
	pathStr, err := s.pkgSearchPathField("path", true)
	if err != nil {
		return nil, err
	}
	name := s.strArgText(nameRes)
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
	err = s.forEachSearchCandidate(pathStr, rel, func(rawCand string) (bool, error) {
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
		if s.isClosedOrClosing() {
			if f != nil {
				_ = f.Close()
			}
			return false, ErrStateClosed
		}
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
			if s.isClosedOrClosing() {
				return false, ErrStateClosed
			}
			msg, jerr := s.joinStrings("error reading module '", name, "' from file '", cand, "': is a directory")
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		if s.isClosedOrClosing() {
			_ = f.Close()
			return false, ErrStateClosed
		}
		fn, err := s.LoadFileReader(f, "@"+cand)
		if err != nil {
			_ = f.Close()
			if s.isClosedOrClosing() || errors.Is(err, ErrStateClosed) {
				return false, ErrStateClosed
			}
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
			msg, jerr := s.joinStrings("error loading module '", name, "' from file '", cand, "':\n\t", err.Error())
			if jerr != nil {
				return false, jerr
			}
			return false, errors.New(msg)
		}
		if s.isClosedOrClosing() {
			_ = f.Close()
			return false, ErrStateClosed
		}
		fnPin := s.pinTempValues(fn, NilValue(), NilValue())
		_ = f.Close()
		if s.isClosedOrClosing() {
			fnPin.unpin(s)
			return false, ErrStateClosed
		}
		candStr, ierr := s.Intern(cand)
		fnPin.unpin(s)
		if ierr != nil {
			return false, ierr
		}
		if s.isClosedOrClosing() {
			return false, ErrStateClosed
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
