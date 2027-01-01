//go:build (arm64 || amd64) && !moeluafloatnil && !moeluafaithful && !moeluaregcheck

package vm

import "github.com/yuchanns/moelua/internal/bytecode"

// stepAsmCold executes one instruction that exited either the Plan 9 direct-threaded
// interpreter or the native JIT loop (cold opcode, IC miss, allocation, GC barrier,
// metamethod, vararg call, or native call).
//
//go:noinline
func (s *State) stepAsmCold(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value, entryDepth int) (nextPC int, reload bool, done bool, err error) {
	pc := ipc + 1
	a := uint8(w >> bytecode.PosA)

	op := bytecode.OpCode(w & 0x7f)
	switch op {
	case bytecode.OP_GETUPVAL:
		uv := s.closureUpval(ev.cl, int(uint8(w>>bytecode.PosB)))
		if uv.isClosed() {
			regs[a] = uv.closed
		} else if uv.isOwnedBy(th) {
			regs[a] = ev.stack[uv.stackIdx]
		} else {
			regs[a] = s.getCrossThreadUpval(uv)
		}
		return pc, false, false, nil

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
		return pc, false, false, nil

	case bytecode.OP_GETTABUP:
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.getTabUpSlow(th, ev, ipc, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_GETFIELD:
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.getFieldSlow(th, ev, ipc, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_SETFIELD:
		ra := regs[a]
		if ra.IsTable() {
			if icSlots := ev.bp.icSlots; uint(ipc) < uint(len(icSlots)) {
				t := s.asTable(ra)
				var val Value
				if w.K() {
					val = ev.consts[uint8(w>>bytecode.PosC)]
				} else {
					val = regs[uint8(w>>bytecode.PosC)]
				}
				ic := icAt(ev.bp.ic, icSlots[ipc])
				if ic.setFieldFast(s, t, val, s.protoEpoch) {
					return pc, false, false, nil
				}
			}
		}
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.setFieldSlow(th, ev, ipc, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_NEWTABLE:
		if !s.gcNeedsStep() && !s.allocCanFail() && !w.K() && w.VC() == 0 && w.VB() <= 2 {
			if t := s.newSmallRecordTable(); t != nil {
				regs[a] = TableValue(t)
				return pc + 1, false, false, nil
			}
		}
		goto cold

	case bytecode.OP_SELF:
		regs[a+1] = regs[uint8(w>>bytecode.PosB)]
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.selfSlow(th, ev, ipc, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_GETI:
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.getISlow(th, ev, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_GETTABLE:
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.getTableSlow(th, ev, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_SETI:
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.setISlow(th, ev, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_SETTABLE:
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.setTableSlow(th, ev, w, regs)
		return pc, pushed, false, serr

	case bytecode.OP_ADDI:
		// Reached only when rb is neither int nor float: fall through to OP_MMBINI at pc.
		return pc, false, false, nil

	case bytecode.OP_LEN:
		rb := regs[uint8(w>>bytecode.PosB)]
		if rb.IsTable() {
			t := s.asTable(rb)
			if !t.hasMeta() {
				regs[a].setInt(t.Len(s))
				return pc, false, false, nil
			}
		} else if rb.IsString() {
			regs[a].setInt(int64(s.asString(rb).Len))
			return pc, false, false, nil
		}
		goto cold

	case bytecode.OP_CALL:
		fn := regs[a]
		b := int(uint8(w >> bytecode.PosB))
		c := int(uint8(w >> bytecode.PosC))
		nargs := b - 1
		if b == 0 {
			nargs = max(0, th.top-(ev.base+int(a)+1))
		}
		if fn.IsNative() {
			nf := s.asNative(fn)
			if nf.Intrinsic != intrNone && (c == 2 || c == 0) && nargs >= 1 {
				if execIntrinsic1(s, nf.Intrinsic, regs, a, nargs) {
					if c == 0 {
						th.top = ev.base + int(a) + 1
					} else if b == 0 {
						th.top = ev.base + int(ev.bp.maxStack)
					}
					return pc, false, false, nil
				}
			}
		}
		ev.frames[ev.ci].pc = pc
		pushed, serr := s.callSlow(th, ev, w, int(a), nargs, c-1)
		return pc, pushed, false, serr

	case bytecode.OP_FORPREP:
		ev.frames[ev.ci].pc = pc
		th.top = ev.base + int(ev.bp.maxStack)
		skip, serr := s.forPrepSlow(regs, a)
		if serr != nil {
			if s.handleError(th, entryDepth, serr) {
				return 0, true, false, nil
			}
			return 0, false, false, serr
		}
		if skip {
			pc += w.Bx() + 1
		}
		return pc, false, false, nil

	case bytecode.OP_TFORCALL:
		fn := regs[a]
		c := int(uint8(w >> bytecode.PosC))
		if s.nCcalls < maxCCalls-1 && fn.tag == tagStaticNative {
			if idx := fn.staticNativeIdx(); idx != 0 && s.natives.entries[idx].Intrinsic == intrIPairsIter && regs[a+1].IsTable() {
				t := s.asTable(regs[a+1])
				if !t.hasMeta() && regs[a+3].IsInt() {
					ni := regs[a+3].Int() + 1
					if ni >= 1 && uint64(ni-1) < uint64(t.arrLen) {
						v := rawGetIntDense(t.arrKind, s.arena.PtrFast(t.arrRef), uintptr(ni-1))
						if writeIPairsResult(regs, int(a)+3, c, ni, v) {
							return pc + 1 - ev.insns.at(pc).Bx(), false, false, nil
						}
						return pc + 1, false, false, nil
					}
					return s.tforIPairsCold(t, ev, pc, regs, int(a)+3, c, ni), false, false, nil
				}
			}
		}
		ev.frames[ev.ci].pc = pc
		newPC, pushed, serr := s.tforCallStepSlow(th, ev, pc, a, c)
		return newPC, pushed, false, serr

	default:
		if op == bytecode.OP_TFORPREP {
			tmp := regs[a+3]
			if tmp.IsFalsy() && ev.base+int(a)+2 > int(th.tbclist) && s.intrFlag == nil {
				regs[a+3] = regs[a+2]
				regs[a+2] = tmp
				return pc + w.Bx(), false, false, nil
			}
		}
	}

cold:
	ev.frames[ev.ci].pc = pc
	action, newPC, cerr := s.coldOp(th, ev, ipc, w, regs, entryDepth)
	if cerr != nil {
		return 0, false, false, cerr
	}
	switch action {
	case coldContinue:
		return newPC, false, false, nil
	case coldReload:
		return 0, true, false, nil
	case coldReturn:
		return 0, false, true, nil
	}
	return pc, false, false, nil
}

//go:noinline
func (s *State) tforIPairsCold(t *Table, ev *frameEnv, pc int, regs *[256]Value, base, c int, ni int64) int {
	if writeIPairsResult(regs, base, c, ni, t.RawGetInt(s, ni)) {
		return pc + 1 - ev.insns.at(pc).Bx()
	}
	return pc + 1
}
