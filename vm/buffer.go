package vm

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/luastdlib"
)

// ErrBufferClosed is returned when operations are attempted on a finished or closed Buffer.
var ErrBufferClosed = errors.New("moelua: buffer already finished or closed")

// Buffer is a memory-accounted incremental Lua string builder backed by the VM's
// luaL_Buffer box lifecycle (matching PUC-Rio Lua 5.5.1 lauxlib.h luaL_Buffer).
//
// Buffer starts unboxed in an inline LUAL_BUFFERSIZE (1024 B) scratch array and spills
// lazily into a MemoryLimit/MemoryResource-accounted _UBOX* to-be-closed userdata box
// when growth exceeds 1024 bytes. Buffer implements io.Writer, io.StringWriter,
// io.ByteWriter, and io.Closer. Call Finish to intern the final Lua string Value, or
// Close (safe to defer unconditionally) to release backing storage and propagate any
// _UBOX*.__close error on error paths.
type Buffer struct {
	s           *State
	box         luaBufBox
	buf         []byte
	stackBuf    [luastdlib.LuaBufferSize]byte
	ownerRef    arena.ObjRef
	ownerUDRef  arena.ObjRef
	ownerBoxGen uint32
	ownerDepth  int
	ownerBase   int
	done        bool
}

// NewBuffer creates a new incremental Lua string Buffer bound to s (matching luaL_buffinit /
// luaL_buffinitsize). When size is provided (extra elements beyond the first are ignored),
// the buffer is pre-sized for size[0] bytes and spills immediately into a budgeted _UBOX*
// box if size[0] exceeds LUAL_BUFFERSIZE (1024 B); otherwise it stays unboxed inline until
// growth spills past 1024 B.
func (s *State) NewBuffer(size ...int) (*Buffer, error) {
	if s.IsClosed() {
		return nil, ErrStateClosed
	}
	preSize := 0
	if len(size) > 0 {
		preSize = size[0]
		if preSize < 0 {
			return nil, fmt.Errorf("moelua: negative buffer size %d", preSize)
		}
	}
	b := &Buffer{s: s, box: luaBufBox{noScratch: true}}
	b.buf = b.stackBuf[:0]
	if preSize > 0 {
		nb, err := b.box.initSize(s, int64(preSize), NilValue(), NilValue())
		b.box.closeUnmod = false
		b.captureSlotOwner()
		if err != nil {
			if cerr := b.Close(); cerr != nil {
				return nil, cerr
			}
			return nil, err
		}
		if nb != nil {
			b.buf = adoptLuaBuf(b.buf, nb)
		}
	}
	return b, nil
}

func (b *Buffer) captureSlotOwner() {
	if !b.box.hasSlot || b.s == nil || b.s.IsClosed() {
		return
	}
	th := b.s.cur()
	if th == nil || th.nframe <= 0 {
		return
	}
	if b.ownerRef == arena.NullRef {
		frames := th.framesSlice(b.s.arena)
		b.ownerRef = th.self
		b.ownerDepth = th.nframe
		b.ownerBase = frames[th.nframe-1].base
	}
	if b.ownerUDRef == arena.NullRef && b.box.boxGen != 0 {
		boxSlot := b.box.slot + int(b.box.extraSlots)
		if st := th.stackSlice(b.s.arena); boxSlot < len(st) && st[boxSlot].IsUserdata() {
			u := arena.AsSmall[Userdata](b.s.arena, st[boxSlot].Ref())
			if u.boxGen == b.box.boxGen {
				b.ownerUDRef = u.self
				b.ownerBoxGen = u.boxGen
			}
		}
	}
}

func (b *Buffer) sameOwnerSlot(th *Thread) bool {
	boxSlot := b.box.slot + int(b.box.extraSlots)
	st := th.stackSlice(b.s.arena)
	if b.ownerUDRef != arena.NullRef {
		if boxSlot < th.top && boxSlot < len(st) && st[boxSlot].IsUserdata() && st[boxSlot].Ref() == b.ownerUDRef {
			return arena.AsSmall[Userdata](b.s.arena, b.ownerUDRef).boxGen == b.ownerBoxGen
		}
		// compactFrameTBCAndPayload (YieldK/CallK/CallProtectedK) can slide active TBC
		// slots down toward ownerBase within the same native frame without moving above
		// b.box.slot; relocate b.box.slot in-place if our exact (udRef, boxGen) moved down.
		top := min(b.box.slot, min(th.top, len(st)))
		for idx := top - 1; idx >= b.ownerBase; idx-- {
			if st[idx].IsUserdata() && st[idx].Ref() == b.ownerUDRef {
				if arena.AsSmall[Userdata](b.s.arena, b.ownerUDRef).boxGen == b.ownerBoxGen {
					b.box.slot = idx - int(b.box.extraSlots)
					return true
				}
			}
		}
		return false
	}
	if boxSlot >= th.top || boxSlot >= len(st) || b.box.onBox || b.box.boxGen != 0 {
		return false
	}
	return st[boxSlot].IsNil() || st[boxSlot] == lightUDTokenValue((uint64(b.ownerDepth)<<32)|uint64(b.box.slot+1))
}

func (b *Buffer) onOwnerFrame() bool {
	if !b.box.hasSlot || b.ownerRef == arena.NullRef {
		return true
	}
	th := b.s.cur()
	if th == nil || th.self != b.ownerRef || th.nframe != b.ownerDepth || th.nframe <= 0 {
		return false
	}
	frames := th.framesSlice(b.s.arena)
	if frames[th.nframe-1].kind != frameNative || frames[th.nframe-1].base != b.ownerBase {
		return false
	}
	return b.sameOwnerSlot(th)
}

func (b *Buffer) ownerFrameStillLive() bool {
	if b.ownerRef == arena.NullRef || b.s == nil || b.s.IsClosed() || !b.s.arena.IsLive(b.ownerRef) {
		return false
	}
	ownerTh := arena.AsSmall[Thread](b.s.arena, b.ownerRef)
	if ownerTh.nframe < b.ownerDepth {
		return false
	}
	frames := ownerTh.framesSlice(b.s.arena)
	if frames[b.ownerDepth-1].kind != frameNative || frames[b.ownerDepth-1].base != b.ownerBase {
		return false
	}
	return b.sameOwnerSlot(ownerTh)
}

func (b *Buffer) boxFreed() bool {
	if b.box.state != nil && b.box.state.freed {
		return true
	}
	if b.box.udRef != arena.NullRef {
		if b.s.arena == nil || !b.s.arena.IsLive(b.box.udRef) {
			return true
		}
		u := arena.AsSmall[Userdata](b.s.arena, b.box.udRef)
		if !u.isBufBox() || u.isBufBoxClosed() || u.boxGen != b.box.boxGen {
			return true
		}
	}
	return false
}

func (b *Buffer) storageLive() bool {
	if b == nil || b.done || b.s == nil || b.s.IsClosed() {
		return false
	}
	if b.box.hasSlot && !b.onOwnerFrame() {
		return false
	}
	return !b.boxFreed()
}

func (b *Buffer) checkOpen() error {
	if b == nil || b.s == nil || b.s.IsClosed() {
		return ErrStateClosed
	}
	if b.done || b.boxFreed() {
		return ErrBufferClosed
	}
	if b.box.hasSlot && !b.onOwnerFrame() {
		return fmt.Errorf("moelua: cannot use spilled buffer outside its creating thread or frame")
	}
	return nil
}

func (b *Buffer) ensureSpace(extra int, rootVal Value) error {
	if extra <= 0 {
		return nil
	}
	wasHasSlot := b.box.hasSlot
	nb, err := b.box.prepare(b.s, len(b.buf), extra, rootVal, NilValue())
	b.box.closeUnmod = false
	if err != nil {
		if !b.s.IsClosed() {
			if !wasHasSlot && b.box.hasSlot && !b.box.onBox {
				// First spill failed before arming _UBOX* TBC; release temporary placeholder
				// slot so the Buffer remains cleanly unboxed.
				b.box.release(b.s)
			} else if b.box.hasSlot {
				b.captureSlotOwner()
			}
		}
		return err
	}
	b.captureSlotOwner()
	if nb != nil {
		b.buf = adoptLuaBuf(b.buf, nb)
	}
	return nil
}

// Write appends p to b, implementing io.Writer (analogous to luaL_addlstring).
func (b *Buffer) Write(p []byte) (int, error) {
	if err := b.checkOpen(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := b.ensureSpace(len(p), NilValue()); err != nil {
		return 0, err
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// WriteString appends str to b, implementing io.StringWriter (analogous to luaL_addstring).
func (b *Buffer) WriteString(str string) (int, error) {
	if err := b.checkOpen(); err != nil {
		return 0, err
	}
	if len(str) == 0 {
		return 0, nil
	}
	if err := b.ensureSpace(len(str), NilValue()); err != nil {
		return 0, err
	}
	b.buf = append(b.buf, str...)
	return len(str), nil
}

// WriteByte appends a single byte c to b, implementing io.ByteWriter (analogous to luaL_addchar).
func (b *Buffer) WriteByte(c byte) error {
	if err := b.checkOpen(); err != nil {
		return err
	}
	if err := b.ensureSpace(1, NilValue()); err != nil {
		return err
	}
	b.buf = append(b.buf, c)
	return nil
}

// WriteValue appends a Lua string or number Value to b without invoking __tostring
// metamethods, keeping string Values rooted across any buffer growth or GC step
// (matching PUC-Rio luaL_addvalue -> lua_tolstring).
func (b *Buffer) WriteValue(v Value) error {
	if err := b.checkOpen(); err != nil {
		return err
	}
	switch {
	case v.IsString():
		ls := b.s.asString(v)
		n := int(ls.Len)
		if n == 0 {
			return nil
		}
		if err := b.ensureSpace(n, v); err != nil {
			return err
		}
		// Re-read after potential GC/growth; v was rooted across prepare.
		b.buf = append(b.buf, b.s.strVal(v)...)
		return nil
	case v.IsInt():
		var tmp [32]byte
		num := strconv.AppendInt(tmp[:0], v.Int(), 10)
		if err := b.ensureSpace(len(num), NilValue()); err != nil {
			return err
		}
		b.buf = append(b.buf, num...)
		return nil
	case v.IsFloat():
		num := FormatFloat(v.Float())
		if err := b.ensureSpace(len(num), NilValue()); err != nil {
			return err
		}
		b.buf = append(b.buf, num...)
		return nil
	default:
		return fmt.Errorf("moelua: Buffer.WriteValue expects string or number, got %s", b.s.objTypeName(v))
	}
}

// WriteGsub appends str to b with every non-overlapping literal occurrence of pattern
// replaced by repl (matching PUC-Rio luaL_addgsub). When pattern is empty, str is written
// verbatim without looping.
func (b *Buffer) WriteGsub(str, pattern, repl string) error {
	if err := b.checkOpen(); err != nil {
		return err
	}
	if pattern == "" {
		_, err := b.WriteString(str)
		return err
	}
	for {
		idx := strings.Index(str, pattern)
		if idx < 0 {
			_, err := b.WriteString(str)
			return err
		}
		if idx > 0 {
			if _, err := b.WriteString(str[:idx]); err != nil {
				return err
			}
		}
		if len(repl) > 0 {
			if _, err := b.WriteString(repl); err != nil {
				return err
			}
		}
		str = str[idx+len(pattern):]
	}
}

// Len returns the current number of buffered bytes (matching luaL_bufflen).
func (b *Buffer) Len() int {
	if !b.storageLive() {
		return 0
	}
	return len(b.buf)
}

// Bytes returns a read-only view of the currently buffered bytes (valid until the next
// mutation, Reset, Finish, or Close).
func (b *Buffer) Bytes() []byte {
	if !b.storageLive() {
		return nil
	}
	return b.buf
}

// Reset discards buffered bytes so b can be reused while still open.
func (b *Buffer) Reset() {
	if !b.storageLive() {
		return
	}
	b.buf = b.buf[:0]
}

func (b *Buffer) checkTBCLIFO() error {
	if !b.box.tbcArmed || !b.box.hasSlot {
		return nil
	}
	th := b.s.cur()
	if th == nil {
		return nil
	}
	boxSlot := b.box.slot + int(b.box.extraSlots)
	if int(th.tbclist) > boxSlot {
		return fmt.Errorf("moelua: cannot close buffer before newer to-be-closed variable")
	}
	return nil
}

func (b *Buffer) closeArmedSlot() error {
	var closeErr error
	if b.box.tbcArmed {
		if !b.box.tryFastCloseUnmodified(b.s) {
			if th := b.s.cur(); th != nil && b.box.hasSlot {
				boxSlot := b.box.slot + int(b.box.extraSlots)
				if int(th.tbclist) == boxSlot {
					b.box.tbcArmed = false
					closeErr = b.box.closeTBCSlotSync(b.s, th, boxSlot)
				} else {
					b.box.tbcArmed = false
				}
			} else {
				b.box.tbcArmed = false
			}
		}
	}
	if closeErr != nil {
		if !b.s.IsClosed() && !errors.Is(closeErr, errCoroCloseSelf) {
			b.box.release(b.s)
		} else if !b.s.IsClosed() {
			b.box.freeScratchBuf(b.s)
			b.box.hasSlot = false
		}
		return closeErr
	}
	b.box.release(b.s)
	return nil
}

// Finish interns the buffered bytes as a Lua string Value, closes any armed _UBOX*
// to-be-closed buffer slot, runs Lua 5.5.1's post-push GC check, and marks b finished
// (matching PUC-Rio luaL_pushresult).
func (b *Buffer) Finish() (Value, error) {
	if err := b.checkOpen(); err != nil {
		return NilValue(), err
	}
	if err := b.checkTBCLIFO(); err != nil {
		return NilValue(), err
	}
	hadSlot := b.box.hasSlot
	b.done = true
	res, err := b.box.finishBytes(b.s, b.buf)
	b.buf = nil
	if err != nil {
		if !b.s.IsClosed() {
			if b.box.tbcArmed {
				b.box.hasSlot = hadSlot
				if th := b.s.cur(); th != nil && th.closeSelfPending {
					b.box.tbcArmed = false
					b.box.hasSlot = false
					b.box.freeScratchBuf(b.s)
				} else if closeErr := b.closeArmedSlot(); closeErr != nil {
					return NilValue(), closeErr
				}
			} else if hadSlot {
				if th := b.s.cur(); th != nil && th.closeSelfPending {
					b.box.freeScratchBuf(b.s)
				} else {
					if th != nil {
						resSlot := b.box.slot + int(b.box.extraSlots) + 1
						if th.top == resSlot+1 {
							popNativeSlot(b.s, th, resSlot, NilValue())
						}
					}
					b.box.hasSlot = true
					b.box.release(b.s)
				}
			}
		}
		return NilValue(), err
	}
	return res, nil
}

// Close releases any unfinalized buffer storage, closes any armed _UBOX* frame slot, and
// returns any error raised by _UBOX*.__close or a debug hook (implementing io.Closer).
// Safe to defer unconditionally and idempotent after Finish or prior Close.
func (b *Buffer) Close() error {
	if b == nil || b.done {
		return nil
	}
	if b.s == nil || b.s.IsClosed() {
		b.done = true
		b.buf = nil
		if b.box.state != nil {
			b.box.state.ext.FreeDirect()
		}
		return nil
	}
	if b.box.hasSlot && !b.onOwnerFrame() {
		if b.ownerFrameStillLive() {
			return fmt.Errorf("moelua: cannot close spilled buffer from another thread or frame")
		}
		b.done = true
		b.buf = nil
		b.box.tbcArmed = false
		b.box.hasSlot = false
		b.box.release(b.s)
		return nil
	}
	if b.box.hasSlot && b.box.tbcArmed {
		if th := b.s.cur(); th != nil && th.closeSelfPending {
			b.done = true
			b.buf = nil
			b.box.tbcArmed = false
			b.box.hasSlot = false
			b.box.freeScratchBuf(b.s)
			return nil
		}
	}
	if err := b.checkTBCLIFO(); err != nil {
		return err
	}
	b.done = true
	b.buf = nil
	return b.closeArmedSlot()
}

// Gsub returns a Lua string Value with every non-overlapping literal occurrence of pattern
// in str replaced by repl (matching PUC-Rio luaL_gsub), built via Buffer.
func (s *State) Gsub(str, pattern, repl string) (res Value, err error) {
	b, err := s.NewBuffer()
	if err != nil {
		return NilValue(), err
	}
	defer func() {
		if cerr := b.Close(); cerr != nil {
			res = NilValue()
			err = cerr
		}
	}()
	if err = b.WriteGsub(str, pattern, repl); err != nil {
		return NilValue(), err
	}
	return b.Finish()
}
