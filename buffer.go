package moelua

import (
	"strings"

	"github.com/yuchanns/moelua/vm"
)

const inlineBufferSize = 512

// Buffer builds Lua strings incrementally with an inline 512-byte initial buffer
// (matching PUC-Rio luaL_Buffer). Dynamic growth is accounted against the owning
// State's memory limit and AllocHook, and long results (> 40 bytes) transfer ownership
// directly as external strings without an extra copy.
//
// Always finish a Buffer with Result, ResultSize, or Close to release any accounted
// dynamic buffer memory.
type Buffer struct {
	s       *State
	buf     []byte
	charged int64
	inline  [inlineBufferSize]byte
}

// NewBuffer creates a string builder bound to s (matching luaL_buffinit / luaL_buffinitsize).
// An optional initial capacity hint may be provided.
func (s *State) NewBuffer(size ...int) (*Buffer, error) {
	b := &Buffer{s: s}
	b.buf = b.inline[:0]
	if len(size) > 0 && size[0] > inlineBufferSize {
		if err := b.grow(size[0]); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (b *Buffer) grow(needCap int) error {
	if needCap <= cap(b.buf) {
		return nil
	}
	newCap := cap(b.buf) * 2
	if newCap < needCap {
		newCap = needCap
	}
	if newCap < inlineBufferSize*2 {
		newCap = inlineBufferSize * 2
	}
	delta := int64(newCap) - b.charged
	if delta > 0 {
		if err := b.s.vm.AdjustExtraMem(delta); err != nil {
			return err
		}
		b.charged += delta
	}
	next := make([]byte, len(b.buf), newCap)
	copy(next, b.buf)
	b.buf = next
	return nil
}

// Reserve ensures space for at least n additional bytes and returns the writable slice
// of length n (matching luaL_prepbuffsize). Call Commit(written) or ResultSize(written)
// after writing into the returned slice.
func (b *Buffer) Reserve(n int) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	need := len(b.buf) + n
	if need < len(b.buf) {
		return nil, b.s.vm.AdjustExtraMem(1 << 31) // triggers ErrMem cleanly
	}
	if need > cap(b.buf) {
		if err := b.grow(need); err != nil {
			return nil, err
		}
	}
	return b.buf[len(b.buf):need], nil
}

// Commit advances the buffer length by n bytes previously written into the slice returned
// by Reserve (matching luaL_addsize).
func (b *Buffer) Commit(n int) {
	if n <= 0 {
		return
	}
	if len(b.buf)+n > cap(b.buf) {
		n = cap(b.buf) - len(b.buf)
	}
	b.buf = b.buf[:len(b.buf)+n]
}

// WriteByte appends a single byte (implements io.ByteWriter; matching luaL_addchar).
func (b *Buffer) WriteByte(c byte) error {
	if len(b.buf)+1 > cap(b.buf) {
		if err := b.grow(len(b.buf) + 1); err != nil {
			return err
		}
	}
	b.buf = append(b.buf, c)
	return nil
}

// Write appends p to the buffer (implements io.Writer; matching luaL_addlstring).
func (b *Buffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	need := len(b.buf) + len(p)
	if need > cap(b.buf) {
		if err := b.grow(need); err != nil {
			return 0, err
		}
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// WriteString appends str to the buffer (implements io.StringWriter; matching luaL_addstring).
func (b *Buffer) WriteString(str string) (int, error) {
	if len(str) == 0 {
		return 0, nil
	}
	need := len(b.buf) + len(str)
	if need > cap(b.buf) {
		if err := b.grow(need); err != nil {
			return 0, err
		}
	}
	b.buf = append(b.buf, str...)
	return len(str), nil
}

// WriteValue converts v to a string (honoring __tostring / __name) and appends it
// (matching luaL_addvalue).
func (b *Buffer) WriteValue(v Value) error {
	str, err := b.s.vm.ToStringValue(v)
	if err != nil {
		return err
	}
	_, err = b.WriteString(str)
	return err
}

// WriteGSub appends src with every literal occurrence of pat replaced by rep
// (matching luaL_addgsub).
func (b *Buffer) WriteGSub(src, pat, rep string) error {
	if pat == "" {
		_, err := b.WriteString(src)
		return err
	}
	rem := src
	for {
		idx := strings.Index(rem, pat)
		if idx < 0 {
			_, err := b.WriteString(rem)
			return err
		}
		if _, err := b.WriteString(rem[:idx]); err != nil {
			return err
		}
		if _, err := b.WriteString(rep); err != nil {
			return err
		}
		rem = rem[idx+len(pat):]
	}
}

// Len returns the current number of buffered bytes (matching luaL_bufflen).
func (b *Buffer) Len() int {
	return len(b.buf)
}

// Bytes returns the currently buffered byte slice (matching luaL_buffaddr).
func (b *Buffer) Bytes() []byte {
	return b.buf
}

// Result finalizes the buffer into a Lua string Value owned by s and resets the buffer
// (matching luaL_pushresult).
func (b *Buffer) Result() (Value, error) {
	if b.charged > 0 {
		v, err := b.s.vm.TryExternalStringPrecharged(b.buf, b.charged)
		if err != nil {
			return vm.NilValue(), err
		}
		b.charged = 0
		b.buf = b.inline[:0]
		return v, nil
	}
	ls, err := b.s.vm.TryInternBytes(b.buf)
	if err != nil {
		return vm.NilValue(), err
	}
	b.buf = b.inline[:0]
	return vm.StringValue(ls), nil
}

// ResultSize commits n bytes written into a previously reserved slice and finalizes the
// buffer into a Lua string Value (matching luaL_pushresultsize).
func (b *Buffer) ResultSize(n int) (Value, error) {
	b.Commit(n)
	return b.Result()
}

// Close releases any dynamically charged buffer memory without producing a Lua string.
// Idempotent.
func (b *Buffer) Close() {
	if b == nil {
		return
	}
	if b.charged > 0 {
		_ = b.s.vm.AdjustExtraMem(-b.charged)
		b.charged = 0
	}
	b.buf = b.inline[:0]
}
