package moelua

import (
	"fmt"
	"io"
	"strings"
)

// Buffer is a streaming Lua 5.5 string builder (matching PUC-Rio luaL_Buffer) implementing
// io.Writer, io.ByteWriter, and io.StringWriter. Internal capacity growth is tracked under
// the owning State's memory limit and AllocHook; TryResult hands off buffers longer than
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

// NewBuffer creates a new empty Buffer bound to s (matching luaL_buffinit).
func (s *State) NewBuffer() *Buffer {
	return &Buffer{state: s}
}

// TryNewBufferSize creates a new Buffer pre-allocated with capacity size under s's memory controls
// (matching luaL_buffinitsize).
func (s *State) TryNewBufferSize(size int) (*Buffer, error) {
	if !s.ready() {
		return nil, ErrStateClosed
	}
	if size < 0 {
		return nil, fmt.Errorf("moelua: buffer size must be non-negative")
	}
	b := &Buffer{state: s}
	if size > 0 {
		if err := b.growTo(size); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// NewBufferSize is the non-error convenience form of TryNewBufferSize (returns nil on failure).
func (s *State) NewBufferSize(size int) *Buffer {
	b, err := s.TryNewBufferSize(size)
	if err != nil {
		return nil
	}
	return b
}

func (b *Buffer) releaseCharged() {
	if b != nil && b.charged > 0 && b.state.ready() {
		b.state.vm.ReleaseExtraMem(b.charged)
		b.charged = 0
	}
}

func (b *Buffer) growTo(needCap int) error {
	if b == nil || !b.state.ready() {
		return ErrStateClosed
	}
	if needCap <= cap(b.buf) {
		return nil
	}
	newCap := cap(b.buf) * 2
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
// into the returned slice, call CommitSize(n) to advance b's length.
func (b *Buffer) PrepSize(sz int) ([]byte, error) {
	if b == nil || !b.state.ready() {
		return nil, ErrStateClosed
	}
	if sz < 0 {
		return nil, fmt.Errorf("moelua: negative buffer prepare size")
	}
	curLen := len(b.buf)
	if err := b.growTo(curLen + sz); err != nil {
		return nil, err
	}
	return b.buf[curLen : curLen+sz], nil
}

// CommitSize advances b's logical length by n bytes written into the slice returned by PrepSize
// (matching luaL_addsize).
func (b *Buffer) CommitSize(n int) {
	if b == nil || n <= 0 {
		return
	}
	newLen := len(b.buf) + n
	if newLen > cap(b.buf) {
		newLen = cap(b.buf)
	}
	b.buf = b.buf[:newLen]
}

// AddByte appends a single byte c to b (matching luaL_addchar).
func (b *Buffer) AddByte(c byte) error {
	if b == nil || !b.state.ready() {
		return ErrStateClosed
	}
	if err := b.growTo(len(b.buf) + 1); err != nil {
		return err
	}
	b.buf = append(b.buf, c)
	return nil
}

// AddBytes appends p to b (matching luaL_addlstring).
func (b *Buffer) AddBytes(p []byte) error {
	if b == nil || !b.state.ready() {
		return ErrStateClosed
	}
	if len(p) == 0 {
		return nil
	}
	if err := b.growTo(len(b.buf) + len(p)); err != nil {
		return err
	}
	b.buf = append(b.buf, p...)
	return nil
}

// AddString appends str to b (matching luaL_addstring).
func (b *Buffer) AddString(str string) error {
	if b == nil || !b.state.ready() {
		return ErrStateClosed
	}
	if len(str) == 0 {
		return nil
	}
	if err := b.growTo(len(b.buf) + len(str)); err != nil {
		return err
	}
	b.buf = append(b.buf, str...)
	return nil
}

// AddValue converts v to a string (honoring __tostring / __name metamethods, matching
// luaL_addvalue) and appends it to b.
func (b *Buffer) AddValue(v Value) error {
	if b == nil || !b.state.ready() {
		return ErrStateClosed
	}
	if v.IsString() {
		str, _ := b.state.StringView(v)
		return b.AddString(str)
	}
	str, err := b.state.ToStringMeta(v)
	if err != nil {
		return err
	}
	return b.AddString(str)
}

// AddGSub appends src to b with all literal occurrences of pat replaced by repl
// (matching PUC-Rio luaL_addgsub).
func (b *Buffer) AddGSub(src, pat, repl string) error {
	if b == nil || !b.state.ready() {
		return ErrStateClosed
	}
	if pat == "" {
		return b.AddString(src)
	}
	for {
		idx := strings.Index(src, pat)
		if idx < 0 {
			return b.AddString(src)
		}
		if idx > 0 {
			if err := b.AddString(src[:idx]); err != nil {
				return err
			}
		}
		if len(repl) > 0 {
			if err := b.AddString(repl); err != nil {
				return err
			}
		}
		src = src[idx+len(pat):]
	}
}

// Sub removes the last n bytes from b (matching luaL_buffsub).
func (b *Buffer) Sub(n int) {
	if b == nil || n <= 0 {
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
	if b == nil {
		return 0
	}
	return len(b.buf)
}

// Bytes returns a slice view of b's current accumulated bytes (matching luaL_buffaddr).
func (b *Buffer) Bytes() []byte {
	if b == nil {
		return nil
	}
	return b.buf
}

// Write implements io.Writer.
func (b *Buffer) Write(p []byte) (int, error) {
	if err := b.AddBytes(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// WriteByte implements io.ByteWriter.
func (b *Buffer) WriteByte(c byte) error {
	return b.AddByte(c)
}

// WriteString implements io.StringWriter.
func (b *Buffer) WriteString(s string) (int, error) {
	if err := b.AddString(s); err != nil {
		return 0, err
	}
	return len(s), nil
}

// TryResult finalizes b into a Lua string Value and resets b (matching luaL_pushresult).
// When Len() > 40, b transfers ownership of its internal []byte backing slice directly into
// a zero-copy Lua 5.5 external string without copying the payload.
func (b *Buffer) TryResult() (Value, error) {
	if b == nil || !b.state.ready() {
		return Nil(), ErrStateClosed
	}
	s := b.state
	owned := b.buf
	b.releaseCharged()
	b.buf = nil

	if len(owned) <= 40 {
		return s.TryBytes(owned)
	}
	// Hand off ownership of owned directly as a zero-copy managed external string
	// (no-op release callback keeps memory accounting active until GC/Close sweeps it).
	return s.TryExternalString(owned, func() {})
}

// Result is the non-error convenience form of TryResult (returns Nil() on failure).
func (b *Buffer) Result() Value {
	v, err := b.TryResult()
	if err != nil {
		return Nil()
	}
	return v
}
