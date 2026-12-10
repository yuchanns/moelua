package vm

import (
	"math"
	"runtime"
	"strings"
)

// maxLuaSize matches PUC-Rio llimits.h:MAX_SIZE (min(MAX_SIZET, MAX_INT64)).
const maxLuaSize = math.MaxInt

// Buffer is a streaming Lua 5.5 string builder matching lauxlib.c:luaL_Buffer.
// It implements io.Writer, io.ByteWriter, and io.StringWriter.
// Small payloads (<= LUAL_BUFFERSIZE = 1024 B) stay in a stack-resident inline
// array with zero self-pointers and zero heap allocations; larger payloads grow
// via State-accounted tempMem and transfer ownership directly to an external Lua
// string on Result/ResultSize without inflating collectgarbage("count").
type Buffer struct {
	s          *State
	tm         tempMem
	heap       []byte // nil while using inline[:n] (no self-pointer so var b Buffer stays on stack)
	n          int    // active length in inline when heap == nil
	cancelWork int
	closed     bool
	hostPanic  bool
	inline     [luaLBufferSize]byte
}

func (b *Buffer) notifyErr(err error) error {
	if err == nil || !b.hostPanic {
		return err
	}
	return b.s.NotifyAtPanic(err)
}

// NewBuffer creates a streaming Buffer on s. If an initial size > 0 is given,
// it reserves capacity immediately (matching luaL_buffinitsize).
func (s *State) NewBuffer(size ...int) (*Buffer, error) {
	b := new(Buffer)
	b.init(s)
	b.hostPanic = true
	if len(size) > 0 && size[0] > 0 {
		if err := b.ensure(size[0]); err != nil {
			b.Close()
			return nil, s.NotifyAtPanic(err)
		}
	}
	return b, nil
}

func (b *Buffer) init(s *State) {
	b.s = s
	b.tm = s.beginTempMem()
	b.heap = nil
	b.n = 0
	b.cancelWork = 0
	b.closed = false
	b.hostPanic = false
}

func (b *Buffer) hasCancel() bool {
	return b.s.ctx != nil || b.s.insnLimit > 0
}

func (b *Buffer) accountCancel(n int) error {
	if !b.hasCancel() {
		return nil
	}
	b.cancelWork += n
	if b.cancelWork >= strCloneCancelChunk {
		b.cancelWork = 0
		return b.s.checkNativeCancelStep()
	}
	return nil
}

// Close releases any uncommitted temporary memory accounted to the State.
// It is idempotent and safe to defer even when Result/ResultSize succeeds.
func (b *Buffer) Close() {
	if b.closed {
		return
	}
	b.closed = true
	b.tm.release()
	b.heap = nil
	b.n = 0
}

func (b *Buffer) ensure(sz int) error {
	curLen := b.Len()
	if sz < 0 || uint64(sz) >= uint64(maxLuaSize)-uint64(curLen) {
		return b.s.auxError("resulting string too large")
	}
	if b.heap == nil {
		if len(b.inline)-b.n >= sz {
			return nil
		}
		newCap := max(len(b.inline)*2, b.n+sz)
		if err := b.tm.check(int64(newCap), 0); err != nil {
			return err
		}
		nb, ok := tryMakeBytes(b.n, newCap)
		if !ok {
			return b.s.memError()
		}
		b.tm.track(int64(newCap))
		copy(nb, b.inline[:b.n])
		b.heap = nb
		b.n = 0
		return nil
	}
	if cap(b.heap)-len(b.heap) >= sz {
		return nil
	}
	curCap := cap(b.heap)
	var newCap int
	if uint64(curCap) >= uint64(maxLuaSize)/2 {
		newCap = maxLuaSize
	} else {
		newCap = curCap * 2
	}
	if need := len(b.heap) + sz; newCap < need {
		newCap = need
	}
	if err := b.tm.check(int64(newCap), 0); err != nil {
		return err
	}
	nb, ok := tryMakeBytes(len(b.heap), newCap)
	if !ok {
		return b.s.memError()
	}
	b.tm.track(int64(newCap))
	copy(nb, b.heap)
	b.heap = nb
	return nil
}

func tryMakeBytes(length, capacity int) (out []byte, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, isRuntime := r.(runtime.Error); isRuntime {
				out = nil
				ok = false
				return
			}
			panic(r)
		}
	}()
	return make([]byte, length, capacity), true
}

// PrepSize ensures at least n additional bytes of writable space and returns a
// slice of length n backed by the buffer. Call CommitSize(written) after writing.
func (b *Buffer) PrepSize(n int) ([]byte, error) {
	if err := b.ensure(n); err != nil {
		return nil, b.notifyErr(err)
	}
	if b.heap == nil {
		return b.inline[b.n : b.n+n], nil
	}
	cur := len(b.heap)
	return b.heap[cur : cur+n], nil
}

// CommitSize advances the buffer length by n bytes previously written into a
// slice returned by PrepSize (matching luaL_addsize).
func (b *Buffer) CommitSize(n int) {
	if n <= 0 {
		return
	}
	if b.heap == nil {
		b.n += n
		return
	}
	b.heap = b.heap[:len(b.heap)+n]
}

// Write appends p to the buffer, implementing io.Writer.
func (b *Buffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !b.hasCancel() {
		if b.heap == nil && len(p) <= len(b.inline)-b.n {
			b.n += copy(b.inline[b.n:], p)
			return len(p), nil
		}
		if err := b.ensure(len(p)); err != nil {
			return 0, b.notifyErr(err)
		}
		b.heap = append(b.heap, p...)
		return len(p), nil
	}
	n, err := b.writeBytesChunked(p)
	if err != nil {
		err = b.notifyErr(err)
	}
	return n, err
}

func (b *Buffer) writeBytesChunked(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		rem := strCloneCancelChunk - b.cancelWork
		if rem <= 0 {
			if err := b.s.checkNativeCancelStep(); err != nil {
				return written, err
			}
			b.cancelWork = 0
			rem = strCloneCancelChunk
		}
		n := min(len(p), rem)
		if b.heap == nil && n <= len(b.inline)-b.n {
			b.n += copy(b.inline[b.n:], p[:n])
		} else {
			if err := b.ensure(n); err != nil {
				return written, err
			}
			b.heap = append(b.heap, p[:n]...)
		}
		p = p[n:]
		written += n
		b.cancelWork += n
		if b.cancelWork >= strCloneCancelChunk {
			if err := b.s.checkNativeCancelStep(); err != nil {
				return written, err
			}
			b.cancelWork = 0
		}
	}
	return written, nil
}

// WriteByte appends a single byte to the buffer, implementing io.ByteWriter.
func (b *Buffer) WriteByte(c byte) error {
	if b.heap == nil {
		if b.n < len(b.inline) {
			b.inline[b.n] = c
			b.n++
			return b.accountCancel(1)
		}
	} else if len(b.heap) < cap(b.heap) {
		b.heap = append(b.heap, c)
		return b.accountCancel(1)
	}
	if err := b.ensure(1); err != nil {
		return b.notifyErr(err)
	}
	b.heap = append(b.heap, c)
	return b.accountCancel(1)
}

// WriteString appends str to the buffer, implementing io.StringWriter.
func (b *Buffer) WriteString(str string) (int, error) {
	if len(str) == 0 {
		return 0, nil
	}
	if !b.hasCancel() {
		if b.heap == nil && len(str) <= len(b.inline)-b.n {
			b.n += copy(b.inline[b.n:], str)
			return len(str), nil
		}
		if err := b.ensure(len(str)); err != nil {
			return 0, b.notifyErr(err)
		}
		b.heap = append(b.heap, str...)
		return len(str), nil
	}
	n, err := b.writeStringChunked(str)
	if err != nil {
		err = b.notifyErr(err)
	}
	return n, err
}

func (b *Buffer) writeStringChunked(str string) (int, error) {
	written := 0
	for len(str) > 0 {
		rem := strCloneCancelChunk - b.cancelWork
		if rem <= 0 {
			if err := b.s.checkNativeCancelStep(); err != nil {
				return written, err
			}
			b.cancelWork = 0
			rem = strCloneCancelChunk
		}
		n := min(len(str), rem)
		if b.heap == nil && n <= len(b.inline)-b.n {
			b.n += copy(b.inline[b.n:], str[:n])
		} else {
			if err := b.ensure(n); err != nil {
				return written, err
			}
			b.heap = append(b.heap, str[:n]...)
		}
		str = str[n:]
		written += n
		b.cancelWork += n
		if b.cancelWork >= strCloneCancelChunk {
			if err := b.s.checkNativeCancelStep(); err != nil {
				return written, err
			}
			b.cancelWork = 0
		}
	}
	return written, nil
}

// AddValue appends a Lua string or number value to the buffer (matching luaL_addvalue,
// which uses lua_tolstring without calling __tostring). Non-string/non-number values
// append zero bytes.
func (b *Buffer) AddValue(v Value) error {
	if v.IsString() {
		total := b.s.strLen(b.s.asString(v))
		if total == 0 {
			return nil
		}
		if !b.hasCancel() {
			if b.heap == nil && total <= len(b.inline)-b.n {
				b.n += copy(b.inline[b.n:], b.s.strOf(v))
				return nil
			}
			mark := b.s.PinTempMark()
			b.s.PinTemp(v)
			defer b.s.UnpinTemp(mark)
			if err := b.ensure(total); err != nil {
				return b.notifyErr(err)
			}
			// Re-fetch string bytes after ensure in case emergency GC moved/compacted Arena.
			b.heap = append(b.heap, b.s.strOf(v)...)
			return nil
		}
		mark := b.s.PinTempMark()
		b.s.PinTemp(v)
		defer b.s.UnpinTemp(mark)
		for off := 0; off < total; {
			rem := strCloneCancelChunk - b.cancelWork
			if rem <= 0 {
				if err := b.s.checkNativeCancelStep(); err != nil {
					return err
				}
				b.cancelWork = 0
				rem = strCloneCancelChunk
			}
			n := min(total-off, rem)
			if b.heap == nil && n <= len(b.inline)-b.n {
				b.n += copy(b.inline[b.n:], b.s.strOf(v)[off:off+n])
			} else {
				if err := b.ensure(n); err != nil {
					return b.notifyErr(err)
				}
				b.heap = append(b.heap, b.s.strOf(v)[off:off+n]...)
			}
			off += n
			b.cancelWork += n
			if b.cancelWork >= strCloneCancelChunk {
				if err := b.s.checkNativeCancelStep(); err != nil {
					return err
				}
				b.cancelWork = 0
			}
		}
		return nil
	}
	if v.IsNumber() {
		_, err := b.WriteString(b.s.FormatValue(v))
		return err
	}
	return nil
}

// AddGSub appends src with all literal occurrences of pat replaced by repl
// (matching lauxlib.c:luaL_addgsub).
func (b *Buffer) AddGSub(src, pat, repl string) error {
	if pat == "" {
		_, err := b.WriteString(src)
		return err
	}
	if !b.hasCancel() {
		for {
			idx := strings.Index(src, pat)
			if idx < 0 {
				_, err := b.WriteString(src)
				return err
			}
			if idx > 0 {
				if _, err := b.WriteString(src[:idx]); err != nil {
					return err
				}
			}
			if repl != "" {
				if _, err := b.WriteString(repl); err != nil {
					return err
				}
			}
			src = src[idx+len(pat):]
		}
	}
	for len(src) > 0 {
		if len(pat) > len(src) {
			_, err := b.WriteString(src)
			return err
		}
		win := len(src)
		if len(src) > strCloneCancelChunk && len(pat) <= len(src)-strCloneCancelChunk {
			win = strCloneCancelChunk + len(pat) - 1
		}
		idx := strings.Index(src[:win], pat)
		if idx < 0 {
			if win == len(src) {
				_, err := b.WriteString(src)
				return err
			}
			if _, err := b.WriteString(src[:strCloneCancelChunk]); err != nil {
				return err
			}
			src = src[strCloneCancelChunk:]
			continue
		}
		if idx > 0 {
			if _, err := b.WriteString(src[:idx]); err != nil {
				return err
			}
		}
		if repl != "" {
			if _, err := b.WriteString(repl); err != nil {
				return err
			}
		}
		if err := b.accountCancel(len(pat)); err != nil {
			return err
		}
		src = src[idx+len(pat):]
	}
	return nil
}

// Sub removes the last n bytes from the buffer (matching luaL_buffsub).
func (b *Buffer) Sub(n int) {
	if n <= 0 {
		return
	}
	if b.heap == nil {
		if n >= b.n {
			b.n = 0
			return
		}
		b.n -= n
		return
	}
	if n >= len(b.heap) {
		b.heap = b.heap[:0]
		return
	}
	b.heap = b.heap[:len(b.heap)-n]
}

// Len returns the current buffered byte length (matching luaL_bufflen).
func (b *Buffer) Len() int {
	if b.heap == nil {
		return b.n
	}
	return len(b.heap)
}

// Bytes returns the currently buffered slice (matching luaL_buffaddr).
func (b *Buffer) Bytes() []byte {
	if b.heap == nil {
		return b.inline[:b.n]
	}
	return b.heap
}

// Result finalizes the buffer into a Lua string Value and releases temporary accounting
// (matching lauxlib.c:luaL_pushresult). Payloads <= LUAL_BUFFERSIZE copy directly from
// the stack-resident inline buffer with zero heap allocation; larger payloads transfer
// ownership into an external Lua string with zero extra copy.
func (b *Buffer) Result() (Value, error) {
	if b.heap == nil {
		n := b.n
		b.n = 0
		b.closed = true
		b.tm.release()
		ls, err := b.s.TryInternBytes(b.inline[:n])
		if err != nil {
			return NilValue(), b.notifyErr(err)
		}
		return StringValue(ls), nil
	}
	raw := b.heap
	b.heap = nil
	b.closed = true
	b.tm.release()
	v, err := b.s.tryBufferBytes(raw)
	if err != nil {
		return NilValue(), b.notifyErr(err)
	}
	return v, nil
}

// ResultSize commits n bytes written into the last PrepSize slice and finalizes the
// buffer into a Lua string Value (matching lauxlib.c:luaL_pushresultsize).
func (b *Buffer) ResultSize(n int) (Value, error) {
	b.CommitSize(n)
	return b.Result()
}
