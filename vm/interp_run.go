//go:build !moeluaregcheck

//go:generate go run ../internal/gen/interpgen

package vm

import (
	"math"

	"github.com/yuchanns/moelua/bytecode"
)

// frameEnv holds frame metadata in stack memory so Go's register allocator does
// not spill/reload loop-carried variables across every dispatch back-edge.
type frameEnv struct {
	cl         *Closure
	bp         *boundProto
	consts     []Value
	insns      codeWords
	stack      []Value
	frames     []callFrame
	base       int
	ci         int
	entryDepth int
}

// run executes Lua frames on Thread th's flat call stack until returning below entryDepth.
// Lua->Lua calls push CallFrames and continue in this single loop (zero Go recursion).
func (s *State) run(th *Thread, entryDepth int) error {
	var ev frameEnv
	ev.entryDepth = entryDepth
	var regs *[256]Value
	var pc int
	var pushed bool
	var err error

reloadFrame:
	if th.nframe <= entryDepth {
		return nil
	}
	ev.frames = th.framesSlice(s.arena)
	cf := &ev.frames[th.nframe-1]
	if cf.kind != frameLua || cf.finish != finishNone {
		done, err := s.prepareLuaFrame(th, entryDepth)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if th.hookMask != 0 || s.hasInterruptControl() {
			return s.runHooked(th, entryDepth)
		}
		ev.frames = th.framesSlice(s.arena)
		cf = &ev.frames[th.nframe-1]
	}
	ev.ci = th.nframe - 1
	ev.cl = s.frameClosure(cf)
	if bp := s.boundProtoOf(ev.cl); bp != ev.bp {
		ev.bp = bp
		ev.consts = bp.consts
		ev.insns = bp.insns
	}
	ev.base = cf.base
	pc = cf.pc
	ev.stack = th.stackSlice(s.arena)
	regs = windowIn(ev.stack, ev.base)

	for {
		regs = nonNilWindow(regs)
		w, nextPC := ev.insns.at(pc), pc+1
		pc = nextPC
		a := uint8(w >> bytecode.PosA)

		switch bytecode.OpCode(w & 0x7f) {
		case bytecode.OP_MOVE:
			regs[a] = regs[uint8(w>>bytecode.PosB)]
			continue

		case bytecode.OP_LOADI:
			regs[a].SetInt(int64(w.SBx()))
			continue

		case bytecode.OP_LOADF:
			regs[a].SetFloat(float64(w.SBx()))
			continue

		case bytecode.OP_LOADK:
			regs[a] = ev.consts[w.Bx()]
			continue

		case bytecode.OP_LOADFALSE:
			regs[a].SetBool(false)
			continue

		case bytecode.OP_LFALSESKIP:
			regs[a].SetBool(false)
			pc++
			continue

		case bytecode.OP_LOADTRUE:
			regs[a].SetBool(true)
			continue

		case bytecode.OP_LOADNIL:
			b := int(uint8(w >> bytecode.PosB))
			for i := 0; i <= b; i++ {
				regs[uint8(int(a)+i)].SetNil()
			}
			continue

		case bytecode.OP_GETUPVAL:
			uv := s.closureUpval(ev.cl, int(uint8(w>>bytecode.PosB)))
			if uv.isClosed() {
				regs[a] = uv.closed
			} else if uv.isOwnedBy(th) {
				regs[a] = ev.stack[uv.stackIdx]
			} else {
				regs[a] = s.getCrossThreadUpval(uv)
			}
			continue

		case bytecode.OP_SETUPVAL:
			uv := s.closureUpval(ev.cl, int(uint8(w>>bytecode.PosB)))
			val := regs[a]
			if uv.isClosed() {
				s.setClosedUpvalVal(uv, val)
			} else if uv.isOwnedBy(th) {
				ev.stack[uv.stackIdx] = val
			} else {
				s.setCrossThreadUpval(uv, val)
			}
			continue

		case bytecode.OP_GETTABUP:
			uv := s.closureUpval(ev.cl, int(uint8(w>>bytecode.PosB)))
			var tv Value
			if uv.isClosed() {
				tv = uv.closed
			} else if uv.isOwnedBy(th) {
				tv = ev.stack[uv.stackIdx]
			} else {
				tv = s.getCrossThreadUpval(uv)
			}
			if OptimizeEnabled && tv.IsTable() {
				t := s.asTable(tv)
				if v, ok := icAt(ev.bp.ic, ev.bp.icSlots[pc-1]).getTabUpFast(s.arena, t); ok {
					regs[a] = v
					continue
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.getTabUpSlow(th, &ev, pc-1, w, regs)
			goto slowFinish

		case bytecode.OP_GETFIELD:
			rb := regs[uint8(w>>bytecode.PosB)]
			if OptimizeEnabled && rb.IsTable() {
				t := s.asTable(rb)
				ic := icAt(ev.bp.ic, ev.bp.icSlots[pc-1])
				if ic.hitOwnSlot(t) {
					if v := t.slotAt(s.arena, int(ic.slot)); !v.IsNil() || ic.noMeta {
						regs[a] = v
						continue
					}
				}
				if v, ok := ic.getFieldFast(s.arena, t, s.protoEpoch); ok {
					regs[a] = v
					continue
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.getFieldSlow(th, &ev, pc-1, w, regs)
			goto slowFinish

		case bytecode.OP_SETFIELD:
			ra := regs[a]
			if OptimizeEnabled && ra.IsTable() {
				t := s.asTable(ra)
				var val Value
				if w.K() {
					val = ev.consts[uint8(w>>bytecode.PosC)]
				} else {
					val = regs[uint8(w>>bytecode.PosC)]
				}
				ic := icAt(ev.bp.ic, ev.bp.icSlots[pc-1])
				if ic.hitSetOwnSlot(t) {
					if sp := t.slotPtr(s.arena, int(ic.slot)); !sp.IsNil() || ic.noMeta {
						*sp = val
						s.tableBarrier(t, val)
						continue
					}
				}
				if ic.setFieldFast(s, t, val, s.protoEpoch) {
					continue
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.setFieldSlow(th, &ev, pc-1, w, regs)
			goto slowFinish

		case bytecode.OP_NEWTABLE:
			if OptimizeEnabled && !s.gcNeedsStep() && !s.memCtrl && !w.K() && w.VC() == 0 && w.VB() <= 2 {
				if t := s.newSmallRecordTable(); t != nil {
					regs[a] = TableValue(t)
					pc++
					continue
				}
			}
			goto cold

		case bytecode.OP_SELF:
			rb := regs[uint8(w>>bytecode.PosB)]
			regs[a+1] = rb
			if OptimizeEnabled && rb.IsTable() {
				t := s.asTable(rb)
				ic := icAt(ev.bp.ic, ev.bp.icSlots[pc-1])
				if ic.hitOwnSlot(t) {
					if v := t.slotAt(s.arena, int(ic.slot)); !v.IsNil() || ic.noMeta {
						regs[a] = v
						continue
					}
				}
				if v, ok := ic.getFieldFast(s.arena, t, s.protoEpoch); ok {
					regs[a] = v
					continue
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.selfSlow(th, &ev, pc-1, w, regs)
			goto slowFinish

		case bytecode.OP_GETI:
			rb := regs[uint8(w>>bytecode.PosB)]
			if rb.IsTable() {
				t := s.asTable(rb)
				idx := uint64(int64(uint8(w>>bytecode.PosC)) - 1)
				if idx < uint64(t.arrLen) {
					if OptimizeEnabled {
						if t.arrKind == arrInt {
							regs[a].SetInt(t.arrIntAt(s.arena, idx))
							continue
						}
						if t.arrKind == arrFloat {
							regs[a].SetFloat(t.arrFloatAt(s.arena, idx))
							continue
						}
					}
					if !OptimizeEnabled || t.arrKind == arrGeneric {
						v := *t.arrValPtr(s.arena, idx)
						if !v.IsNil() || !t.hasMeta() {
							regs[a] = v
							continue
						}
					}
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.getISlow(th, &ev, w, regs)
			goto slowFinish

		case bytecode.OP_GETTABLE:
			rb := regs[uint8(w>>bytecode.PosB)]
			rc := regs[uint8(w>>bytecode.PosC)]
			if rb.IsTable() && rc.IsInt() {
				t := s.asTable(rb)
				idx := uint64(rc.Int() - 1)
				if idx < uint64(t.arrLen) {
					if OptimizeEnabled {
						if t.arrKind == arrInt {
							regs[a].SetInt(t.arrIntAt(s.arena, idx))
							continue
						}
						if t.arrKind == arrFloat {
							regs[a].SetFloat(t.arrFloatAt(s.arena, idx))
							continue
						}
						if t.arrKind == arrBool {
							regs[a].SetBool(t.arrBoolAt(s.arena, idx))
							continue
						}
					}
					if !OptimizeEnabled || t.arrKind == arrGeneric {
						v := *t.arrValPtr(s.arena, idx)
						if !v.IsNil() || !t.hasMeta() {
							regs[a] = v
							continue
						}
					}
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.getTableSlow(th, &ev, w, regs)
			goto slowFinish

		case bytecode.OP_SETI:
			ra := regs[a]
			if ra.IsTable() {
				t := s.asTable(ra)
				var val Value
				if w.K() {
					val = ev.consts[uint8(w>>bytecode.PosC)]
				} else {
					val = regs[uint8(w>>bytecode.PosC)]
				}
				idx := uint64(int64(uint8(w>>bytecode.PosB)) - 1)
				if idx < uint64(t.arrLen) {
					if OptimizeEnabled && !t.isProto() {
						if t.arrKind == arrInt && val.IsInt() {
							t.setArrIntAt(s.arena, idx, val.Int())
							continue
						}
						if t.arrKind == arrFloat && val.IsFloat() {
							t.setArrFloatAt(s.arena, idx, val.Float())
							continue
						}
					}
					if !OptimizeEnabled || (!t.isProto() && t.arrKind == arrGeneric) {
						vp := t.arrValPtr(s.arena, idx)
						if !vp.IsNil() || !t.hasMeta() {
							*vp = val
							s.tableBarrier(t, val)
							continue
						}
					}
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.setISlow(th, &ev, w, regs)
			goto slowFinish

		case bytecode.OP_SETTABLE:
			ra := regs[a]
			rb := regs[uint8(w>>bytecode.PosB)]
			if ra.IsTable() && rb.IsInt() {
				t := s.asTable(ra)
				var val Value
				if w.K() {
					val = ev.consts[uint8(w>>bytecode.PosC)]
				} else {
					val = regs[uint8(w>>bytecode.PosC)]
				}
				idx := uint64(rb.Int() - 1)
				n := uint64(t.arrLen)
				if !t.isProto() {
					canAppend := idx == n && n < uint64(t.arrCap) && !t.hasHash() && !t.hasMeta()
					if OptimizeEnabled {
						if t.arrKind == arrInt && val.IsInt() {
							if canAppend {
								t.arrLen = uint32(n + 1)
								n++
							}
							if idx < n {
								t.setArrIntAt(s.arena, idx, val.Int())
								continue
							}
						} else if t.arrKind == arrFloat && val.IsFloat() {
							if canAppend {
								t.arrLen = uint32(n + 1)
								n++
							}
							if idx < n {
								t.setArrFloatAt(s.arena, idx, val.Float())
								continue
							}
						} else if t.arrKind == arrBool && val.IsBool() {
							if canAppend {
								t.arrLen = uint32(n + 1)
								n++
							}
							if idx < n {
								t.setArrBoolAt(s.arena, idx, val.IsTrue())
								continue
							}
						}
					}
					if !OptimizeEnabled || t.arrKind == arrGeneric {
						if OptimizeEnabled && canAppend && !val.IsNil() {
							t.arrLen = uint32(n + 1)
							n++
						}
						if idx < n {
							vp := t.arrValPtr(s.arena, idx)
							if !vp.IsNil() || !t.hasMeta() {
								*vp = val
								s.tableBarrier(t, val)
								continue
							}
						}
					}
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.setTableSlow(th, &ev, w, regs)
			goto slowFinish

		case bytecode.OP_ADDI:
			rb := regs[uint8(w>>bytecode.PosB)]
			sc := int64(w.SC())
			if rb.IsInt() {
				regs[a].SetInt(rb.Int() + sc)
				pc++
				continue
			}
			if rb.IsFloat() {
				regs[a].SetFloat(rb.Float() + float64(sc))
				pc++
				continue
			}
			continue

		case bytecode.OP_ADDK:
			rb := regs[uint8(w>>bytecode.PosB)]
			kc := ev.consts[uint8(w>>bytecode.PosC)]
			if BothInt(rb, kc) {
				regs[a].SetInt(rb.Int() + kc.Int())
				pc++
				continue
			}
			if BothFloat(rb, kc) {
				regs[a].SetFloat(rb.Float() + kc.Float())
				pc++
				continue
			}
			goto cold

		case bytecode.OP_SUBK:
			rb := regs[uint8(w>>bytecode.PosB)]
			kc := ev.consts[uint8(w>>bytecode.PosC)]
			if BothInt(rb, kc) {
				regs[a].SetInt(rb.Int() - kc.Int())
				pc++
				continue
			}
			if BothFloat(rb, kc) {
				regs[a].SetFloat(rb.Float() - kc.Float())
				pc++
				continue
			}
			goto cold

		case bytecode.OP_MULK:
			rb := regs[uint8(w>>bytecode.PosB)]
			kc := ev.consts[uint8(w>>bytecode.PosC)]
			if BothInt(rb, kc) {
				regs[a].SetInt(rb.Int() * kc.Int())
				pc++
				continue
			}
			if kc.IsFloat() {
				if rb.IsFloat() {
					regs[a].SetFloat(rb.Float() * kc.Float())
					pc++
					continue
				}
				if rb.IsInt() {
					regs[a].SetFloat(float64(rb.Int()) * kc.Float())
					pc++
					continue
				}
			}
			goto cold

		case bytecode.OP_DIVK:
			rb := regs[uint8(w>>bytecode.PosB)]
			kc := ev.consts[uint8(w>>bytecode.PosC)]
			if BothFloat(rb, kc) {
				regs[a].SetFloat(rb.Float() / kc.Float())
				pc++
				continue
			}
			goto cold

		case bytecode.OP_BANDK:
			rb := regs[uint8(w>>bytecode.PosB)]
			kc := ev.consts[uint8(w>>bytecode.PosC)]
			if rb.IsInt() {
				regs[a].SetInt(rb.Int() & kc.Int())
				pc++
				continue
			}
			goto cold

		case bytecode.OP_SHRI:
			rb := regs[uint8(w>>bytecode.PosB)]
			sc := w.SC()
			if rb.IsInt() && uint(sc) < 64 {
				regs[a].SetInt(int64(uint64(rb.Int()) >> uint(sc)))
				pc++
				continue
			}
			goto cold

		case bytecode.OP_ADD:
			rb := regs[uint8(w>>bytecode.PosB)]
			rc := regs[uint8(w>>bytecode.PosC)]
			if BothInt(rb, rc) {
				regs[a].SetInt(rb.Int() + rc.Int())
				pc++
				continue
			}
			if BothFloat(rb, rc) {
				regs[a].SetFloat(rb.Float() + rc.Float())
				pc++
				continue
			}
			if rb.IsFloat() && rc.IsInt() {
				regs[a].SetFloat(rb.Float() + float64(rc.Int()))
				pc++
				continue
			}
			goto cold

		case bytecode.OP_SUB:
			rb := regs[uint8(w>>bytecode.PosB)]
			rc := regs[uint8(w>>bytecode.PosC)]
			if BothInt(rb, rc) {
				regs[a].SetInt(rb.Int() - rc.Int())
				pc++
				continue
			}
			if BothFloat(rb, rc) {
				regs[a].SetFloat(rb.Float() - rc.Float())
				pc++
				continue
			}
			goto cold

		case bytecode.OP_MUL:
			rb := regs[uint8(w>>bytecode.PosB)]
			rc := regs[uint8(w>>bytecode.PosC)]
			if BothInt(rb, rc) {
				regs[a].SetInt(rb.Int() * rc.Int())
				pc++
				continue
			}
			if BothFloat(rb, rc) {
				regs[a].SetFloat(rb.Float() * rc.Float())
				pc++
				continue
			}
			goto cold

		case bytecode.OP_DIV:
			rb := regs[uint8(w>>bytecode.PosB)]
			rc := regs[uint8(w>>bytecode.PosC)]
			if BothFloat(rb, rc) {
				regs[a].SetFloat(rb.Float() / rc.Float())
				pc++
				continue
			}
			goto cold

		case bytecode.OP_UNM:
			rb := regs[uint8(w>>bytecode.PosB)]
			if rb.IsInt() {
				regs[a].SetInt(-rb.Int())
				continue
			}
			if rb.IsFloat() {
				regs[a].SetFloat(-rb.Float())
				continue
			}
			goto cold

		case bytecode.OP_NOT:
			regs[a].SetBool(regs[uint8(w>>bytecode.PosB)].IsFalsy())
			continue

		case bytecode.OP_LEN:
			rb := regs[uint8(w>>bytecode.PosB)]
			if rb.IsTable() {
				t := s.asTable(rb)
				if !t.hasMeta() {
					regs[a].SetInt(t.Len(s))
					continue
				}
			} else if rb.IsString() {
				regs[a].SetInt(int64(s.strLen(s.asString(rb))))
				continue
			}
			goto cold

		case bytecode.OP_JMP:
			pc += w.SJ()
			continue

		case bytecode.OP_EQ:
			ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
			var cond bool
			if BothInt(ra, rb) {
				cond = ra.Int() == rb.Int()
			} else if ra == rb && !ra.IsFloat() {
				cond = true
			} else if ra.IsTable() && rb.IsTable() {
				if s.asTable(ra).hasMeta() || s.asTable(rb).hasMeta() {
					goto cold
				}
				cond = false
			} else if (ra.IsUserdata() && rb.IsUserdata()) || (ra.IsString() && rb.IsString()) {
				goto cold
			} else {
				cond = RawEqual(ra, rb)
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_LT:
			ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
			var cond bool
			if BothInt(ra, rb) {
				cond = ra.Int() < rb.Int()
			} else if BothFloat(ra, rb) {
				cond = ra.Float() < rb.Float()
			} else {
				goto cold
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_LE:
			ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
			var cond bool
			if BothInt(ra, rb) {
				cond = ra.Int() <= rb.Int()
			} else if BothFloat(ra, rb) {
				cond = ra.Float() <= rb.Float()
			} else {
				goto cold
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_EQK:
			ra, rb := regs[a], ev.consts[uint8(w>>bytecode.PosB)]
			var cond bool
			if ra == rb && !ra.IsFloat() {
				cond = true
			} else if ra.IsString() && rb.IsString() {
				goto cold
			} else {
				cond = RawEqual(ra, rb)
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_EQI:
			ra := regs[a]
			im := int64(w.SB())
			var cond bool
			if ra.IsInt() {
				cond = ra.Int() == im
			} else if ra.IsFloat() {
				cond = ra.Float() == float64(im)
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_LTI:
			ra := regs[a]
			im := int64(w.SB())
			var cond bool
			if ra.IsInt() {
				cond = ra.Int() < im
			} else if ra.IsFloat() {
				cond = ra.Float() < float64(im)
			} else {
				goto cold
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_LEI:
			ra := regs[a]
			im := int64(w.SB())
			var cond bool
			if ra.IsInt() {
				cond = ra.Int() <= im
			} else if ra.IsFloat() {
				cond = ra.Float() <= float64(im)
			} else {
				goto cold
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_GTI:
			ra := regs[a]
			im := int64(w.SB())
			var cond bool
			if ra.IsInt() {
				cond = ra.Int() > im
			} else if ra.IsFloat() {
				cond = ra.Float() > float64(im)
			} else {
				goto cold
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_GEI:
			ra := regs[a]
			im := int64(w.SB())
			var cond bool
			if ra.IsInt() {
				cond = ra.Int() >= im
			} else if ra.IsFloat() {
				cond = ra.Float() >= float64(im)
			} else {
				goto cold
			}
			if cond != w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_TEST:
			if regs[a].IsFalsy() == w.K() {
				pc++
			} else {
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_TESTSET:
			rb := regs[uint8(w>>bytecode.PosB)]
			if rb.IsFalsy() == w.K() {
				pc++
			} else {
				regs[a] = rb
				pc += 1 + ev.insns.at(pc).SJ()
			}
			continue

		case bytecode.OP_CALL:
			fn := regs[a]
			b := int(uint8(w >> bytecode.PosB))
			c := int(uint8(w >> bytecode.PosC))
			nargs := b - 1
			if b == 0 {
				nargs = max(0, th.top-(ev.base+int(a)+1))
			}
			if fn.IsClosure() {
				callee := s.asClosure(fn)
				bp := s.boundProtoOf(callee)
				if !bp.isVararg && th.nframe < th.framesLen() {
					funcIdx := ev.base + int(a)
					newBase := funcIdx + 1
					need := newBase + int(bp.maxStack) + stackSlack
					if need <= th.stackSize() {
						nparams := int(bp.numParams)
						maxStack := int(bp.maxStack)
						clearFrom := min(nargs, nparams)
						if clearFrom < maxStack {
							fillNil(ev.stack[newBase+clearFrom : newBase+maxStack])
						}
						ev.frames[ev.ci].pc = pc
						newCI := th.nframe
						nf := &ev.frames[newCI]
						if nf.dirty {
							*nf = callFrame{}
						}
						s.setFrameClosure(nf, callee)
						nf.base = newBase
						nf.funcIdx = funcIdx
						nf.pc = 0
						nf.nresults = c - 1
						th.nframe = newCI + 1
						if newCI+1 > th.highFrames {
							th.highFrames = newCI + 1
						}
						frameEnd := newBase + maxStack
						th.top = frameEnd
						if frameEnd > th.highStack {
							th.highStack = frameEnd
						}
						ev.ci = newCI
						ev.cl = callee
						if bp != ev.bp {
							ev.bp = bp
							ev.consts = bp.consts
							ev.insns = bp.insns
						}
						ev.base = newBase
						pc = 0
						regs = windowIn(ev.stack, newBase)
						continue
					}
				}
			} else if OptimizeEnabled && fn.IsNative() {
				nf := s.asNative(fn)
				if nf.Intrinsic != intrNone && (c == 2 || c == 0) && nargs >= 1 {
					if ok := execIntrinsic1(s, nf.Intrinsic, regs, a, nargs); ok {
						if c == 0 {
							th.top = ev.base + int(a) + 1
						} else if b == 0 {
							if end := ev.base + int(ev.bp.maxStack); th.top < end {
								th.top = end
							}
						}
						continue
					}
				}
			}
			ev.frames[ev.ci].pc = pc
			pushed, err = s.callSlow(th, &ev, w, int(a), nargs, c-1)
			goto slowFinish

		case bytecode.OP_RETURN0:
			if ev.frames[ev.ci].contFlags != 0 {
				goto cold
			}
			nres := ev.frames[ev.ci].nresults
			funcIdx := ev.frames[ev.ci].funcIdx
			th.nframe--
			if nres > 0 {
				fillNil(ev.stack[funcIdx : funcIdx+nres])
				th.top = funcIdx + nres
			} else {
				th.top = funcIdx
			}
			if th.nframe <= entryDepth {
				return nil
			}
			if nres >= 0 {
				s.restoreCallerTop(th, ev.frames)
			}
			goto reloadFrame

		case bytecode.OP_RETURN1:
			if ev.frames[ev.ci].contFlags != 0 {
				goto cold
			}
			retVal := regs[a]
			nres := ev.frames[ev.ci].nresults
			funcIdx := ev.frames[ev.ci].funcIdx
			th.nframe--
			if nres == 0 {
				th.top = funcIdx
			} else {
				ev.stack[funcIdx] = retVal
				if nres > 1 {
					fillNil(ev.stack[funcIdx+1 : funcIdx+nres])
					th.top = funcIdx + nres
				} else {
					th.top = funcIdx + 1
				}
			}
			if th.nframe <= entryDepth {
				return nil
			}
			if cf := &ev.frames[th.nframe-1]; cf.kind == frameLua && cf.finish == finishNone {
				ev.ci = th.nframe - 1
				ev.cl = s.frameClosure(cf)
				if bp := s.boundProtoOf(ev.cl); bp != ev.bp {
					ev.bp = bp
					ev.consts = bp.consts
					ev.insns = bp.insns
				}
				ev.base = cf.base
				if nres >= 0 {
					th.top = ev.base + int(ev.bp.maxStack)
				}
				pc = cf.pc
				regs = windowIn(ev.stack, ev.base)
				continue
			}
			goto reloadFrame

		case bytecode.OP_FORLOOP:
			if regs[a+1].IsInt() {
				if regs[a].IsInt() && regs[a+2].IsInt() {
					cnt := uint64(regs[a].Int())
					if cnt > 0 {
						regs[a].SetInt(int64(cnt - 1))
						regs[a+2].SetInt(regs[a+2].Int() + regs[a+1].Int())
						pc -= w.Bx()
					}
				}
				continue
			}
			if regs[a+1].IsFloat() && regs[a].IsFloat() && regs[a+2].IsFloat() {
				step := regs[a+1].Float()
				idx := regs[a+2].Float() + step
				lim := regs[a].Float()
				if (step > 0 && idx <= lim) || (step <= 0 && idx >= lim) {
					regs[a+2].SetFloat(idx)
					pc -= w.Bx()
				}
			}
			continue

		case bytecode.OP_FORPREP:
			ev.frames[ev.ci].pc = pc
			skip, err := s.forPrepSlow(regs, a)
			if err != nil {
				if s.handleError(th, entryDepth, err) {
					goto slowReload
				}
				return err
			}
			if skip {
				pc += w.Bx() + 1
			}
			continue

		case bytecode.OP_TFORCALL:
			fn := regs[a]
			c := int(uint8(w >> bytecode.PosC))
			if OptimizeEnabled && fn.IsNative() && s.asNative(fn).Intrinsic == intrIPairsIter && regs[a+1].IsTable() {
				t := s.asTable(regs[a+1])
				if !t.hasMeta() && regs[a+3].IsInt() {
					ni := regs[a+3].Int() + 1
					v := t.RawGetInt(s, ni)
					if v.IsNil() {
						regs[a+3].SetNil()
					} else {
						regs[a+3].SetInt(ni)
						if c >= 2 {
							regs[a+4] = v
							for k := 2; k < c; k++ {
								regs[int(a)+3+k].SetNil()
							}
						}
					}
					w2 := ev.insns.at(pc)
					pc++
					if !regs[a+3].IsNil() {
						pc -= w2.Bx()
					}
					continue
				}
			}
			ev.frames[ev.ci].pc = pc
			pc, pushed, err = s.tforCallSlow(th, &ev, pc, a, c)
			goto slowFinish

		case bytecode.OP_TFORLOOP:
			if !regs[a+3].IsNil() {
				pc -= w.Bx()
			}
			continue

		default:
			goto cold
		}

	cold:
		{
			ev.frames[ev.ci].pc = pc
			action, newPC, err := s.coldOp(th, &ev, pc-1, w, regs, entryDepth)
			if err != nil {
				return err
			}
			switch action {
			case coldContinue:
				pc = newPC
				goto slowContinue
			case coldReload:
				goto slowReload
			case coldReturn:
				return nil
			}
		}
		continue

	slowFinish:
		if err != nil {
			return err
		}
		if pushed {
			goto slowReload
		}

	slowContinue:
		if th.hookMask != 0 || s.hasInterruptControl() {
			th.framesSlice(s.arena)[ev.ci].pc = pc
			return s.runHooked(th, entryDepth)
		}
		ev.frames = th.framesSlice(s.arena)
		ev.stack = th.stackSlice(s.arena)
		regs = windowIn(ev.stack, ev.base)
		continue

	slowReload:
		if th.hookMask != 0 || s.hasInterruptControl() {
			return s.runHooked(th, entryDepth)
		}
		goto reloadFrame
	}
}

// execIntrinsic1 runs single-result hot stdlib intrinsics directly on registers with zero call/slice overhead.
func execIntrinsic1(s *State, intr uint8, regs *[256]Value, a uint8, nargs int) bool {
	arg0 := regs[a+1]
	switch intr {
	case intrMathFloor:
		if arg0.IsInt() {
			regs[a] = arg0
			return true
		}
		if arg0.IsFloat() {
			fl := math.Floor(arg0.Float())
			if i, ok := FloatToIntExact(fl); ok {
				regs[a].SetInt(i)
			} else {
				regs[a].SetFloat(fl)
			}
			return true
		}
	case intrMathCeil:
		if arg0.IsInt() {
			regs[a] = arg0
			return true
		}
		if arg0.IsFloat() {
			cl := math.Ceil(arg0.Float())
			if i, ok := FloatToIntExact(cl); ok {
				regs[a].SetInt(i)
			} else {
				regs[a].SetFloat(cl)
			}
			return true
		}
	case intrMathAbs:
		if arg0.IsInt() {
			x := arg0.Int()
			if x < 0 {
				x = -x
			}
			regs[a].SetInt(x)
			return true
		}
		if arg0.IsFloat() {
			regs[a].SetFloat(math.Abs(arg0.Float()))
			return true
		}
	case intrMathSqrt:
		if f, ok := arg0.ToFloat(); ok {
			regs[a].SetFloat(math.Sqrt(f))
			return true
		}
	case intrMathSin:
		if f, ok := arg0.ToFloat(); ok {
			regs[a].SetFloat(math.Sin(f))
			return true
		}
	case intrMathCos:
		if f, ok := arg0.ToFloat(); ok {
			regs[a].SetFloat(math.Cos(f))
			return true
		}
	case intrRawGet:
		if nargs >= 2 && arg0.IsTable() {
			t := s.asTable(arg0)
			k := regs[a+2]
			if t.hasHash() && k.IsString() {
				ls := s.asString(k)
				if !ls.IsShort() && s.strLen(ls) > strHashCancelChunk &&
					((!ls.IsFixed() && ls.Hash == 0) || (ls.IsFixed() && s.intern.seed != s.intern.frozenSeed())) {
					return false
				}
			}
			regs[a] = t.RawGet(s, k)
			return true
		}
	case intrRawLen:
		if arg0.IsTable() {
			regs[a].SetInt(s.asTable(arg0).Len(s))
			return true
		}
		if arg0.IsString() {
			regs[a].SetInt(int64(s.strLen(s.asString(arg0))))
			return true
		}
	case intrStringLen:
		if arg0.IsString() {
			regs[a].SetInt(int64(s.strLen(s.asString(arg0))))
			return true
		}
	}
	return false
}
