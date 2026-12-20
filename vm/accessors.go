package vm

import (
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

// Accessor layer backing the interpreter, debug, and stdlib call sites over
// per-State noscan Arena storage (all methods are small and inlineable).

// --- State root & GC pacing accessors ---

func (s *State) setCur(th *Thread) {
	if th == nil {
		s.curRef = arena.NullRef
		return
	}
	s.curRef = th.self
}

func (s *State) isMainThread(th *Thread) bool {
	return th != nil && th.self == s.mainThreadRef
}

func (s *State) ownsThread(th *Thread) bool {
	return th != nil && th.self != arena.NullRef && s.arena.IsLive(th.self) && arena.AsSmall[Thread](s.arena, th.self) == th
}

func (s *State) setStringMeta(mt *Table) {
	if mt == nil {
		s.stringMetaRef = arena.NullRef
		s.typeMetaRefs[4] = arena.NullRef
		return
	}
	s.stringMetaRef = mt.self
	s.typeMetaRefs[4] = mt.self
}

func (s *State) gcNeedsStep() bool { return s.collector.NeedsStep() }

// --- Arena GC write barriers ---

func (s *State) barrierTableVal(t *Table, val Value) {
	if val.IsGCObject() && t.hdr.IsBlack() {
		s.barrierBackRef(t.self)
	}
}

// --- Thread storage & lifecycle accessors ---

func (th *Thread) framesLen() int { return th.framesCap }
func (th *Thread) stackSize() int { return th.stackLen }

func (th *Thread) popTBCAtOrAbove(a *arena.Arena, level int) (int, bool) {
	if int(th.tbclist) < level {
		return 0, false
	}
	return th.popTBC(a), true
}

func (th *Thread) topTBCIndex() (int, bool) {
	if th.tbclist < 0 {
		return 0, false
	}
	return int(th.tbclist), true
}

func (th *Thread) callerThread(s *State) *Thread {
	if th.callerRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Thread](s.arena, th.callerRef)
}

func (th *Thread) setCallerThread(_ *State, c *Thread) {
	if c == nil {
		th.callerRef = arena.NullRef
		return
	}
	th.callerRef = c.self
}

// --- callFrame accessors ---

func (s *State) frameClosure(cf *callFrame) *Closure {
	if cf.clRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Closure](s.arena, cf.clRef)
}

func (s *State) setFrameClosure(cf *callFrame, cl *Closure) {
	if cl == nil {
		cf.clRef = arena.NullRef
		return
	}
	cf.clRef = cl.self
}

func (s *State) frameVarargTab(cf *callFrame) *Table {
	if cf.varargTabRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Table](s.arena, cf.varargTabRef)
}

func (s *State) setFrameVarargTab(cf *callFrame, t *Table) {
	if t == nil {
		cf.varargTabRef = arena.NullRef
		return
	}
	cf.varargTabRef = t.self
}

func (cf *callFrame) hasVarargTab() bool { return cf.varargTabRef != arena.NullRef }

// --- Closure & Upvalue accessors ---

func (s *State) closureUpvalCount(cl *Closure) int { return int(cl.nUpvals) }

func (s *State) closureUpval(cl *Closure, idx int) *Upvalue {
	a := s.arena
	uvRef := *(*arena.ObjRef)(unsafe.Add(a.PtrSmall(cl.upvalsRef), uintptr(idx)*unsafe.Sizeof(arena.ObjRef(0))))
	return arena.AsSmall[Upvalue](a, uvRef)
}

func (s *State) setClosureUpval(cl *Closure, idx int, uv *Upvalue) {
	uvRef := arena.NullRef
	if uv != nil {
		uvRef = uv.self
	}
	cl.upvalsSlice(s.arena)[idx] = uvRef
	if cl.hdr.IsBlack() && uvRef != arena.NullRef {
		s.collector.Barrier(&cl.hdr.GCHeader, uvRef)
	}
}

func (uv *Upvalue) isClosed() bool            { return uv.ownerRef == arena.NullRef }
func (uv *Upvalue) isOwnedBy(th *Thread) bool { return uv.ownerRef == th.self }

//go:noinline
func (s *State) getCrossThreadUpval(uv *Upvalue) Value {
	return arena.AsSmall[Thread](s.arena, uv.ownerRef).stackSlice(s.arena)[uv.stackIdx]
}

//go:noinline
func (s *State) setCrossThreadUpval(uv *Upvalue, val Value) {
	arena.AsSmall[Thread](s.arena, uv.ownerRef).stackSlice(s.arena)[uv.stackIdx] = val
}

func (s *State) upvalOwner(uv *Upvalue) *Thread {
	if uv.ownerRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Thread](s.arena, uv.ownerRef)
}

func (s *State) setClosedUpvalVal(uv *Upvalue, val Value) {
	uv.closed = val
	if val.IsGCObject() && uv.hdr.IsBlack() {
		s.collector.Barrier(&uv.hdr, val.Ref())
	}
}

func (s *State) newSubClosure(th *Thread, bp *boundProto, curCl *Closure, base, bx int) (*Closure, error) {
	subRef := bp.sub[bx]
	subAP := s.asProto(subRef)
	sbp := s.protos[subAP.protoIdx]
	sub := sbp.proto
	cl, err := s.allocClosure(subAP, sbp, len(sub.Upvalues))
	if err != nil {
		return nil, err
	}
	upvals := cl.upvalsSlice(s.arena)
	curUpvals := curCl.upvalsSlice(s.arena)
	for i, ud := range sub.Upvalues {
		var uvRef arena.ObjRef
		if ud.InStack != 0 {
			uv := th.findOrCreateUpvalPinned(s, base+int(ud.Idx), ClosureValue(cl))
			if uv == nil {
				return nil, s.ConsumeMemErr()
			}
			uvRef = uv.self
		} else {
			uvRef = curUpvals[ud.Idx]
		}
		upvals[i] = uvRef
		if cl.hdr.IsBlack() && uvRef != arena.NullRef {
			s.collector.Barrier(&cl.hdr.GCHeader, uvRef)
		}
	}
	return cl, nil
}

// --- Dynamic NativeFunc & Userdata helpers ---

func (s *State) nativeUpvalCount(fn Value) int {
	if fn.IsStaticNative() {
		nf := s.asNative(fn)
		if nf == nil {
			return 0
		}
		return max(len(nf.upvals), int(nf.NumUpvals))
	}
	if fn.IsDynNative() {
		an := s.asArenaNative(fn)
		return max(int(an.nUpvals), int(an.numUpvals))
	}
	return 0
}

func (s *State) nativeUpvalGet(fn Value, idx int) (Value, bool) {
	if !fn.IsDynNative() {
		return NilValue(), false
	}
	ups := s.asArenaNative(fn).upvalsSlice(s.arena)
	if idx < 0 || idx >= len(ups) {
		return NilValue(), false
	}
	return ups[idx], true
}

func (s *State) nativeUpvalSet(fn Value, idx int, val Value) bool {
	if !fn.IsDynNative() {
		return false
	}
	an := s.asArenaNative(fn)
	ups := an.upvalsSlice(s.arena)
	if idx < 0 || idx >= len(ups) {
		return false
	}
	ups[idx] = val
	if val.IsGCObject() && an.hdr.IsBlack() {
		s.collector.Barrier(&an.hdr.GCHeader, val.Ref())
	}
	return true
}

func immUpvalTokensMetaBytes(m map[uint32][]uint64) int64 {
	if len(m) == 0 {
		return 0
	}
	var total int64
	for _, ids := range m {
		total += goMapEntryMetaBytes + int64(cap(ids))*int64(unsafe.Sizeof(uint64(0)))
	}
	return total
}

func (s *State) nativeUpvalID(fn Value, idx int) (uint64, error) {
	if fn.IsDynNative() {
		return s.asArenaNative(fn).upvalID(s, fn, idx)
	}
	n := s.nativeUpvalCount(fn)
	sidx := fn.staticNativeIdx()
	ids, exists := s.immUpvalTokens[sidx]
	if len(ids) < n {
		delta := int64(n-cap(ids)) * int64(unsafe.Sizeof(uint64(0)))
		if delta < 0 {
			delta = 0
		}
		if !exists {
			delta += goMapEntryMetaBytes
		}
		if err := s.commitMetadataWithRoots(delta, fn, NilValue(), nil); err != nil {
			return 0, err
		}
		if s.immUpvalTokens == nil {
			s.immUpvalTokens = make(map[uint32][]uint64)
		}
		grown := make([]uint64, n)
		copy(grown, ids)
		ids = grown
		s.immUpvalTokens[sidx] = ids
	}
	if ids[idx] == 0 {
		ids[idx] = s.newUpvalTokenID()
	}
	return ids[idx], nil
}

func (s *State) userdataUValCount(u *Userdata) int { return int(u.nUValues) }

func (s *State) userdataUValGet(u *Userdata, idx int) Value {
	return u.uvalsSlice(s.arena)[idx]
}

// --- Table, Shape & IC accessors ---

func (t *Table) hasMeta() bool { return t.metaRef != arena.NullRef }
func (t *Table) hasHash() bool { return t.hdr.Flags&tblFlagHasHash != 0 }

func (ic *ICEntry) hitOwnSlot(t *Table) bool {
	return ic.kind == icOwnSlot && t.shapeRef == ic.shapeRef
}

func (ic *ICEntry) hitSetOwnSlot(t *Table) bool {
	return ic.kind == icOwnSlot && t.shapeRef == ic.shapeRef && t.hdr.Flags&tblFlagIsProto == 0
}

func (t *Table) shapePtr(a *arena.Arena) *Shape {
	if t.shapeRef == arena.NullRef {
		return nil
	}
	return arena.AsSmall[Shape](a, t.shapeRef)
}

func (sh *Shape) lookupKey(s *State, k *LuaString) int32 { return sh.Lookup(s, k) }
func (sh *Shape) hasMeta() bool                          { return sh.metaRef != arena.NullRef || sh.isMetaProxy() }

func (s *State) tableHashValAt(t *Table, slot int) Value {
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	return h.nodesSlice(s.arena)[slot].val
}

func (ic *ICEntry) differsFromShape(sh *Shape) bool {
	return ic.shapeRef != arena.NullRef && ic.shapeRef != sh.self
}

func (ic *ICEntry) polyLookupFor(s *State, sh *Shape) bool {
	return ic.polyLookup(s.arena, sh.self)
}

func (ic *ICEntry) polySavePrimaryFor(s *State) {
	ic.polySavePrimary(s)
}

func (ic *ICEntry) setOwnSlotFor(sh *Shape, slot int32, noMeta, protoAbsent bool, epoch uint64) {
	ic.setOwnSlot(sh.self, slot, noMeta, protoAbsent, epoch)
}

func (ic *ICEntry) setEnvSlotFor(s *State, t *Table, slot int32, noMeta bool) {
	h := arena.AsSmall[tableHash](s.arena, t.storageRef)
	ic.setEnvSlot(s.arena, t.self, h.dictGen, slot, noMeta)
}

func (ic *ICEntry) setProtoValFor(sh *Shape, v Value, epoch uint64, noMeta bool) {
	ic.setProtoVal(sh.self, v, epoch, noMeta)
}

func (ic *ICEntry) tryPolyGetField(s *State, t *Table) (Value, bool) {
	if ic.kind == icOwnSlot {
		v := t.slotAt(s.arena, int(ic.slot))
		if !v.IsNil() || ic.noMeta || (ic.protoAbsent && s.protoEpoch == ic.epoch) {
			return v, true
		}
	} else if ic.kind == icProtoVal && (ic.noMeta || s.protoEpoch == ic.epoch) {
		return ic.val, true
	}
	return NilValue(), false
}

func (ic *ICEntry) tryPolySetField(s *State, t *Table, val Value) bool {
	if ic.kind == icOwnSlot {
		sp := t.slotPtr(s.arena, int(ic.slot))
		if !sp.IsNil() || ic.noMeta || (ic.protoAbsent && s.protoEpoch == ic.epoch) {
			*sp = val
			if val.IsGCObject() && t.hdr.IsBlack() {
				s.collector.BarrierBack(t.self)
			}
			return true
		}
	} else if ic.kind == icAddSlot && !val.IsNil() && (ic.noMeta || s.protoEpoch == ic.epoch) {
		slot := int(ic.slot)
		if ic.targetShapeRef != arena.NullRef && slot < int(t.slotsCap) {
			t.slotsLen = uint8(slot + 1)
			*t.slotPtr(s.arena, slot) = val
			t.shapeRef = ic.targetShapeRef
			if t.hdr.IsBlack() {
				s.collector.BarrierBack(t.self)
			}
			return true
		}
	}
	return false
}
