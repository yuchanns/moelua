package moelua

import (
	"fmt"
	"io"
	"math"
	"strings"
)

// Buffer is a streaming Lua 5.5 string builder (matching PUC-Rio luaL_Buffer) implementing
// io.Writer, io.ByteWriter, and io.StringWriter. Internal capacity growth is tracked under
// the owning State's memory limit and AllocHook; Result hands off buffers longer than
// 40 bytes as zero-copy external strings.
type Buffer struct {
	state   *State
	buf     []byte
	charged int64
}

var (
	_ io.Writer       = (*Buffer)(nil)
	_ io.ByteWriter   = (*Buffer)(nil)
	_ io.StringWriter = (*Buffer)(nil)
)

// NewBuffer creates a Buffer bound to s (matching luaL_buffinit / luaL_buffinitsize).
// Pass an optional initial capacity size to pre-allocate under s's memory controls.
func (s *State) NewBuffer(size ...int) (*Buffer, error) {
	if len(size) > 1 {
		return nil, fmt.Errorf("moelua: NewBuffer accepts at most 1 size hint, got %d", len(size))
	}
	b := &Buffer{state: s}
	if len(size) == 1 {
		if size[0] < 0 {
			return nil, fmt.Errorf("moelua: buffer size must be non-negative")
		}
		if size[0] > 0 {
			if err := b.growTo(size[0]); err != nil {
				return nil, err
			}
		}
	}
	return b, nil
}

// Close releases any memory charged to the owning State by b and discards buffered bytes.
// Call Close (for example via defer) if a Buffer may be abandoned before Result / ResultSize.
func (b *Buffer) Close() {
	b.releaseCharged()
	b.buf = nil
}

func (b *Buffer) releaseCharged() {
	if b.charged > 0 && !b.state.closed {
		b.state.vm.ReleaseExtraMem(b.charged)
		b.charged = 0
	}
}

func (b *Buffer) growTo(needCap int) error {
	if needCap < 0 {
		return &LuaError{Kind: ErrMem, Message: "not enough memory"}
	}
	if needCap <= cap(b.buf) {
		return nil
	}
	curCap := cap(b.buf)
	var newCap int
	if curCap > math.MaxInt/2 {
		newCap = needCap
	} else {
		newCap = curCap * 2
	}
	if newCap < 64 {
		newCap = 64
	}
	if newCap < needCap {
		newCap = needCap
	}
	delta := int64(newCap) - b.charged
	if delta > 0 {
		if err := b.state.vm.ChargeExtraMem(delta); err != nil {
			return b.state.wrapError(err, ErrMem)
		}
		b.charged += delta
	}
	nb := make([]byte, len(b.buf), newCap)
	copy(nb, b.buf)
	b.buf = nb
	return nil
}

// PrepSize ensures space for sz additional bytes and returns a slice of length sz pointing
// directly at the writable tail of b (matching luaL_prepbuffsize). After writing up to sz bytes
// into the returned slice, call CommitSize(n) or ResultSize(n) to advance b's length.
func (b *Buffer) PrepSize(sz int) ([]byte, error) {
	if sz < 0 {
		return nil, fmt.Errorf("moelua: negative buffer prepare size")
	}
	curLen := len(b.buf)
	if sz > math.MaxInt-curLen {
		return nil, &LuaError{Kind: ErrMem, Message: "not enough memory"}
	}
	if err := b.growTo(curLen + sz); err != nil {
		return nil, err
	}
	return b.buf[curLen : curLen+sz], nil
}

// CommitSize advances b's logical length by n bytes written into the slice returned by PrepSize
// (matching luaL_addsize).
func (b *Buffer) CommitSize(n int) {
	if n <= 0 {
		return
	}
	newLen := len(b.buf) + n
	if newLen > cap(b.buf) {
		newLen = cap(b.buf)
	}
	b.buf = b.buf[:newLen]
}

// Write appends p to b, implementing io.Writer (matching luaL_addlstring).
func (b *Buffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) > math.MaxInt-len(b.buf) {
		return 0, &LuaError{Kind: ErrMem, Message: "not enough memory"}
	}
	if err := b.growTo(len(b.buf) + len(p)); err != nil {
		return 0, err
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// WriteByte appends a single byte c to b, implementing io.ByteWriter (matching luaL_addchar).
func (b *Buffer) WriteByte(c byte) error {
	if len(b.buf) == math.MaxInt {
		return &LuaError{Kind: ErrMem, Message: "not enough memory"}
	}
	if err := b.growTo(len(b.buf) + 1); err != nil {
		return err
	}
	b.buf = append(b.buf, c)
	return nil
}

// WriteString appends str to b, implementing io.StringWriter (matching luaL_addstring).
func (b *Buffer) WriteString(str string) (int, error) {
	if len(str) == 0 {
		return 0, nil
	}
	if len(str) > math.MaxInt-len(b.buf) {
		return 0, &LuaError{Kind: ErrMem, Message: "not enough memory"}
	}
	if err := b.growTo(len(b.buf) + len(str)); err != nil {
		return 0, err
	}
	b.buf = append(b.buf, str...)
	return len(str), nil
}

// AddValue converts v to a string (honoring __tostring / __name metamethods, matching
// luaL_addvalue) and appends it to b.
func (b *Buffer) AddValue(v Value) error {
	if v.IsString() {
		mark := b.state.vm.PinTempMark()
		b.state.vm.PinTemp(v)
		defer b.state.vm.UnpinTemp(mark)
		str, _ := b.state.StringView(v)
		_, err := b.WriteString(str)
		return err
	}
	str, err := b.state.ToStringMeta(v)
	if err != nil {
		return err
	}
	_, err = b.WriteString(str)
	return err
}

// AddGSub appends src to b with all literal occurrences of pat replaced by repl
// (matching PUC-Rio luaL_addgsub).
func (b *Buffer) AddGSub(src, pat, repl string) error {
	if pat == "" {
		_, err := b.WriteString(src)
		return err
	}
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
		if len(repl) > 0 {
			if _, err := b.WriteString(repl); err != nil {
				return err
			}
		}
		src = src[idx+len(pat):]
	}
}

// Sub removes the last n bytes from b (matching luaL_buffsub).
func (b *Buffer) Sub(n int) {
	if n <= 0 {
		return
	}
	if n >= len(b.buf) {
		b.buf = b.buf[:0]
		return
	}
	b.buf = b.buf[:len(b.buf)-n]
}

// Len returns the current byte length of b (matching luaL_bufflen).
func (b *Buffer) Len() int {
	return len(b.buf)
}

// Bytes returns a slice view of b's current accumulated bytes (matching luaL_buffaddr).
func (b *Buffer) Bytes() []byte {
	return b.buf
}

// Result finalizes b into a Lua string Value and resets b (matching luaL_pushresult).
// When Len() > 40, b transfers ownership of its internal []byte backing slice directly into
// a zero-copy Lua 5.5 external string without copying the payload.
func (b *Buffer) Result() (Value, error) {
	s := b.state
	owned := b.buf
	b.releaseCharged()
	b.buf = nil

	if len(owned) <= 40 {
		return s.Bytes(owned)
	}
	return s.ExternalString(owned, func() {})
}

// ResultSize commits n bytes written into the last PrepSize slice and finalizes b
// into a Lua string Value (matching PUC-Rio luaL_pushresultsize).
func (b *Buffer) ResultSize(n int) (Value, error) {
	b.CommitSize(n)
	return b.Result()
}
