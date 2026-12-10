//go:build (arm64 || amd64) && !moeluanojit && !moeluafloatnil && !moeluafaithful && !moeluaregcheck

package vm

import (
	"runtime"
	"slices"
	"unsafe"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/jit/call"
)

// protoHasLoop reports whether p contains any numeric/generic loop or backward branch.
// Protos with loops compile on first entry so top-level compute scripts immediately
// execute natively; loop-free functions wait until jitCompileThreshold calls.
func protoHasLoop(p *bytecode.Proto) bool {
	for _, w := range p.Code {
		switch w.Op() {
		case bytecode.OP_FORLOOP, bytecode.OP_TFORLOOP:
			return true
		case bytecode.OP_JMP:
			if w.SJ() < 0 {
				return true
			}
		}
	}
	return false
}

// getOrCompileJIT returns the compiled jitFunc for bp if already compiled or once
// its hotness threshold is reached. Returns nil while the function remains cold, if
// compilation would exceed State memory/VMA budgets, or if compilation fails/is skipped.
func (s *State) getOrCompileJIT(bp *boundProto) *jitFunc {
	j := s.jit
	if j == nil || !j.enabled {
		return nil
	}
	idx := bp.protoIdx
	j.ensureIdx(idx)
	if f := j.funcs[idx]; f != nil {
		if f.proto == bp.proto {
			return f
		}
		j.invalidateProto(idx)
	}
	if j.entries[idx] == jitEntrySkip {
		return nil
	}
	h := j.hotness[idx] + 1
	j.hotness[idx] = h
	if h < jitCompileThreshold && !protoHasLoop(bp.proto) {
		return nil
	}
	if s.memCtrl {
		estBytes := estimateJITCodeBytes(bp.proto)
		if !s.canGrowCache(estBytes) {
			j.entries[idx] = jitEntrySkip
			return nil
		}
	}
	f, err := getOrCompileSharedTier1(bp, !j.disableSIMD, !s.memCtrl)
	if err != nil || f == nil || len(f.pcEntries) == 0 {
		if f != nil {
			f.free()
		}
		j.entries[idx] = jitEntrySkip
		return nil
	}
	actualBytes := f.memBytes()
	if s.memCtrl && !s.canGrowCache(actualBytes) {
		f.free()
		j.entries[idx] = jitEntrySkip
		return nil
	}
	f.tier = 1
	j.funcs[idx] = f
	j.entries[idx] = f.pcEntries[0]
	j.pcTables[idx] = uintptr(unsafe.Pointer(&f.pcEntries[0]))
	j.codeBytes += actualBytes
	j.liveFuncs++
	return f
}

// maybeUpgradeTier2 recompiles a Tier-1 proto once with live Shape ICs, table array kinds,
// and inlinable leaf callee feedback. Safely frees the replaced code region because all
// native return targets resolve dynamically through pcTables and no native frame is active.
func (s *State) maybeUpgradeTier2(cl *Closure, bp *boundProto, regs *[256]Value) *jitFunc {
	j := s.jit
	if j == nil || !j.enabled {
		return nil
	}
	idx := bp.protoIdx
	if int(idx) >= len(j.funcs) {
		return nil
	}
	old := j.funcs[idx]
	if old == nil || old.tier >= 2 || !old.hasFeedbackQ {
		return old
	}
	oldBytes := old.memBytes()
	if s.memCtrl {
		estBytes := estimateJITCodeBytes(bp.proto)
		if !s.canGrowCache(estBytes) {
			old.tier = 2 // stay on Tier-1 under tight budget without retrying
			return old
		}
	}
	fb := collectJITFeedback(s, cl, bp, regs, !j.disableSIMD)
	f2, err := compileBaselineNative(bp, fb)
	if err != nil || f2 == nil || len(f2.pcEntries) == 0 {
		if f2 != nil {
			f2.free()
		}
		old.tier = 2 // avoid retrying
		return old
	}
	newBytes := f2.memBytes()
	if s.memCtrl && newBytes > oldBytes && !s.canGrowCache(newBytes-oldBytes) {
		f2.free()
		old.tier = 2
		return old
	}
	f2.tier = 2
	if len(fb.FieldICs) > 0 {
		deps := make([]arena.ObjRef, 0, len(fb.FieldICs))
		for _, ff := range fb.FieldICs {
			shRef := arena.ObjRef(ff.ShapeRef)
			if shRef != arena.NullRef && !slices.Contains(deps, shRef) {
				deps = append(deps, shRef)
			}
		}
		f2.depShapes = deps
	}
	if len(fb.InlineCalls) > 0 {
		deps := make([]uint32, 0, len(fb.InlineCalls))
		for _, it := range fb.InlineCalls {
			if it != nil && it.ProtoIdx != 0 && !slices.Contains(deps, it.ProtoIdx) {
				deps = append(deps, it.ProtoIdx)
			}
		}
		f2.depCallees = deps
	}
	if old.hasDeps() && j.tier2DepCount > 0 {
		j.tier2DepCount--
	}
	if f2.hasDeps() {
		j.tier2DepCount++
	}
	j.funcs[idx] = f2
	j.entries[idx] = f2.pcEntries[0]
	j.pcTables[idx] = uintptr(unsafe.Pointer(&f2.pcEntries[0]))
	j.codeBytes += newBytes - oldBytes
	if j.codeBytes < 0 {
		j.codeBytes = 0
	}
	old.free()
	return f2
}

// runJIT executes Lua frames using the native baseline JIT for hot/looping functions,
// falling back to single-instruction stepAsmCold for cold opcodes, IC misses, metamethods,
// allocations, GC barriers, hooks, and cold functions.
func (s *State) runJIT(th *Thread, entryDepth int) error {
	trampEntry, trampEpilogue, ok := getJITTrampoline()
	if !ok {
		if s.hasInterruptControl() {
			return s.runHooked(th, entryDepth)
		}
		return s.runFallbackNoJIT(th, entryDepth)
	}

	var ev frameEnv
	ev.entryDepth = entryDepth
	var ctx jitExecCtx
	ctx.entryDepth = int64(entryDepth)
	ctx.th = uintptr(unsafe.Pointer(th))
	ctx.thSelf = uint32(th.self)
	ctx.epilogue = trampEpilogue
	ctx.sqrtIdx = staticMathSqrtIdx
	ctx.absIdx = staticMathAbsIdx

	var regs *[256]Value
	var pc int
	var jf *jitFunc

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
		if s.needsHookedRun(th) {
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
	if s.abortErr != nil || s.intrFlag != nil || s.ctx != nil {
		reload, err := s.checkAsyncInterrupt(th, &ev, pc, true, entryDepth)
		if err != nil {
			return err
		}
		if reload {
			goto reloadFrame
		}
	}
	if s.jit == nil || !s.jit.enabled {
		if s.needsHookedRun(th) {
			return s.runHooked(th, entryDepth)
		}
		return s.runFallbackNoJIT(th, entryDepth)
	}
	jf = s.getOrCompileJIT(ev.bp)
	if jf != nil && jf.tier == 1 && jf.hasFeedbackQ {
		idx := ev.bp.protoIdx
		s.jit.hotness[idx]++
		if s.jit.hotness[idx] >= 3 {
			jf = s.maybeUpgradeTier2(ev.cl, ev.bp, regs)
		}
	}

	var cachedUpvalCl *Closure
	var cachedUpvalPages uintptr
	for {
		if jf == nil {
			// Cold loop-free function (or compilation skipped): step until return or hot callee.
			ipc := pc
			w := ev.insns.at(ipc)
			nextPC, reload, done, err := s.stepJITUncompiled(th, &ev, ipc, w, regs, entryDepth)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			if left, err := s.leaveJIT(th, ev.ci, nextPC, !reload, entryDepth); left {
				return err
			}
			if reload {
				goto reloadFrame
			}
			if s.abortErr != nil || s.intrFlag != nil || s.ctx != nil {
				ireload, ierr := s.checkAsyncInterrupt(th, &ev, nextPC, true, entryDepth)
				if ierr != nil {
					return ierr
				}
				if ireload {
					goto reloadFrame
				}
			}
			pc = nextPC
			ev.frames = th.framesSlice(s.arena)
			ev.stack = th.stackSlice(s.arena)
			regs = windowIn(ev.stack, ev.base)
			continue
		}

		// Refresh pointer-free JIT execution context from live rooted slices.
		pagesPtr := uintptr(unsafe.Pointer(unsafe.SliceData(s.arena.PagePtrs())))
		ctx.regs = uintptr(unsafe.Pointer(regs))
		ctx.consts = uintptr(unsafe.Pointer(unsafe.SliceData(ev.consts)))
		ctx.pagePtrs = pagesPtr
		ctx.largeSpans = uintptr(unsafe.Pointer(unsafe.SliceData(s.arena.LargeSpans())))
		ctx.stack = uintptr(unsafe.Pointer(unsafe.SliceData(ev.stack)))
		ctx.frames = uintptr(unsafe.Pointer(unsafe.SliceData(ev.frames)))
		ctx.protos = uintptr(unsafe.Pointer(unsafe.SliceData(s.protos)))
		ctx.ic = uintptr(unsafe.Pointer(unsafe.SliceData(ev.bp.ic)))
		ctx.icSlots = uintptr(unsafe.Pointer(unsafe.SliceData(ev.bp.icSlots)))
		if ev.cl != cachedUpvalCl || pagesPtr != cachedUpvalPages {
			cachedUpvalCl = ev.cl
			cachedUpvalPages = pagesPtr
			if ev.cl.upvalsRef != arena.NullRef {
				ctx.clUpvals = uintptr(s.arena.PtrSmall(ev.cl.upvalsRef))
			} else {
				ctx.clUpvals = 0
			}
		}
		ctx.curBP = uintptr(unsafe.Pointer(ev.bp))
		ctx.jitEntries = uintptr(unsafe.Pointer(unsafe.SliceData(s.jit.entries)))
		ctx.jitPCTables = uintptr(unsafe.Pointer(unsafe.SliceData(s.jit.pcTables)))
		ctx.jitProtoCap = int64(len(s.jit.entries))
		ctx.protoEpoch = s.protoEpoch
		ctx.pc = int64(pc)
		if ctx.poll <= 0 {
			ctx.poll = jitPollInterval
		}
		ctx.ci = int64(ev.ci)
		ctx.base = int64(ev.base)
		ctx.deoptID = 0
		ctx.entryPC = jf.pcEntries[pc]

	reenter:
		exitCode := call.Call(trampEntry, unsafe.Pointer(&ctx))
		if exitCode == jitExitDone {
			runtime.KeepAlive(s)
			return nil
		}
		if exitCode == jitExitPoll {
			// Sync active frame if native Lua-to-Lua call/return changed it before polling.
			if ci := int(ctx.ci); ci != ev.ci || int(ctx.base) != ev.base || ctx.curBP != uintptr(unsafe.Pointer(ev.bp)) {
				ev.ci = ci
				ev.base = int(ctx.base)
				cf = &ev.frames[ev.ci]
				ev.cl = s.frameClosure(cf)
				if bp := s.boundProtoOf(ev.cl); bp != ev.bp {
					ev.bp = bp
					ev.consts = bp.consts
					ev.insns = bp.insns
					if int(bp.protoIdx) < len(s.jit.funcs) {
						jf = s.jit.funcs[bp.protoIdx]
					} else {
						jf = nil
					}
				}
				regs = windowIn(ev.stack, ev.base)
			} else if cf := &ev.frames[ev.ci]; cf.clRef != ev.cl.self {
				ev.cl = s.frameClosure(cf)
			}
			pc = int(ctx.pc)
			if s.abortErr != nil || s.intrFlag != nil || s.ctx != nil {
				reload, err := s.checkAsyncInterrupt(th, &ev, pc, true, entryDepth)
				if err != nil {
					runtime.KeepAlive(s)
					return err
				}
				if reload {
					goto reloadFrame
				}
			}
			if s.jit == nil || !s.jit.enabled {
				th.framesSlice(s.arena)[ev.ci].pc = pc
				runtime.KeepAlive(s)
				return s.runFallbackNoJIT(th, entryDepth)
			}
			if jf == nil || pc < 0 || pc >= len(jf.pcEntries) {
				goto reloadFrame
			}
			if jf.tier == 1 && jf.hasFeedbackQ {
				jf = s.maybeUpgradeTier2(ev.cl, ev.bp, regs)
			}
			// Also upgrade a hot Tier-1 callee right before OP_CALL (handles loops calling a
			// helper like NBody's advance() via native JIT-to-JIT tail-jump that never returns to Go).
			if pc >= 0 && pc < len(ev.bp.proto.Code) {
				if cw := ev.bp.proto.Code[pc]; cw.Op() == bytecode.OP_CALL || cw.Op() == bytecode.OP_TAILCALL {
					if fn := regs[cw.A()]; fn.isClosure() {
						if ccl := s.asClosure(fn); ccl != nil {
							cbp := s.boundProtoOf(ccl)
							if cbp != nil && int(cbp.protoIdx) < len(s.jit.funcs) {
								if cjf := s.jit.funcs[cbp.protoIdx]; cjf != nil && cjf.tier == 1 && cjf.hasFeedbackQ {
									s.maybeUpgradeTier2(ccl, cbp, nil)
								}
							}
						}
					}
				}
			}
			// Also upgrade any active Tier-1 frame on the call stack (e.g. when poll fired in a callee).
			for fi := ev.ci - 1; fi >= entryDepth; fi-- {
				fcf := &ev.frames[fi]
				if fcf.kind != frameLua {
					continue
				}
				if fcl := s.frameClosure(fcf); fcl != nil {
					fbp := s.boundProtoOf(fcl)
					if fbp != nil && int(fbp.protoIdx) < len(s.jit.funcs) {
						if fjf := s.jit.funcs[fbp.protoIdx]; fjf != nil && fjf.tier == 1 && fjf.hasFeedbackQ {
							s.maybeUpgradeTier2(fcl, fbp, windowIn(ev.stack, fcf.base))
						}
					}
				}
			}
			ctx.poll = jitPollInterval
			ctx.entryPC = jf.pcEntries[pc]
			goto reenter
		}
		if exitCode == jitExitReload {
			goto reloadFrame
		}

		// jitExitCold: sync frameEnv if native OP_CALL/OP_TAILCALL/OP_RETURN changed active frame.
		if ci := int(ctx.ci); ci != ev.ci || int(ctx.base) != ev.base || ctx.curBP != uintptr(unsafe.Pointer(ev.bp)) {
			ev.ci = ci
			ev.base = int(ctx.base)
			cf = &ev.frames[ev.ci]
			ev.cl = s.frameClosure(cf)
			if bp := s.boundProtoOf(ev.cl); bp != ev.bp {
				ev.bp = bp
				ev.consts = bp.consts
				ev.insns = bp.insns
				if int(bp.protoIdx) < len(s.jit.funcs) {
					jf = s.jit.funcs[bp.protoIdx]
				} else {
					jf = nil
				}
			}
			regs = windowIn(ev.stack, ev.base)
		} else if cf := &ev.frames[ev.ci]; cf.clRef != ev.cl.self {
			ev.cl = s.frameClosure(cf)
		}
		ipc := int(ctx.pc)
		w := ev.insns.at(ipc)
		nextPC, reload, done, err := s.stepAsmCold(th, &ev, ipc, w, regs, entryDepth)
		if err != nil {
			runtime.KeepAlive(s)
			return err
		}
		if done {
			runtime.KeepAlive(s)
			return nil
		}
		if left, err := s.leaveJIT(th, ev.ci, nextPC, !reload, entryDepth); left {
			runtime.KeepAlive(s)
			return err
		}
		if reload {
			goto reloadFrame
		}
		if s.abortErr != nil || s.intrFlag != nil || s.ctx != nil {
			ireload, ierr := s.checkAsyncInterrupt(th, &ev, nextPC, true, entryDepth)
			if ierr != nil {
				runtime.KeepAlive(s)
				return ierr
			}
			if ireload {
				goto reloadFrame
			}
		}
		pc = nextPC
		ev.frames = th.framesSlice(s.arena)
		ev.stack = th.stackSlice(s.arena)
		regs = windowIn(ev.stack, ev.base)
		if jf == nil || jf.proto != ev.bp.proto {
			jf = s.getOrCompileJIT(ev.bp)
		}
	}
}

func (s *State) runFallbackNoJIT(th *Thread, entryDepth int) error {
	return s.run(th, entryDepth)
}

// stepJITUncompiled executes a single bytecode instruction for a cold loop-free function
// (before it reaches jitCompileThreshold) or an uncompilable function, delegating all
// complex opcodes to stepAsmCold/coldOp.
//
//go:noinline
func (s *State) stepJITUncompiled(th *Thread, ev *frameEnv, ipc int, w bytecode.Instruction, regs *[256]Value, entryDepth int) (nextPC int, reload bool, done bool, err error) {
	pc := ipc + 1
	a := uint8(w >> bytecode.PosA)

	switch bytecode.OpCode(w & 0x7f) {
	case bytecode.OP_MOVE:
		regs[a] = regs[uint8(w>>bytecode.PosB)]
		return pc, false, false, nil
	case bytecode.OP_LOADI:
		regs[a].setInt(int64(w.SBx()))
		return pc, false, false, nil
	case bytecode.OP_LOADF:
		regs[a].setFloat(float64(w.SBx()))
		return pc, false, false, nil
	case bytecode.OP_LOADK:
		regs[a] = ev.consts[w.Bx()]
		return pc, false, false, nil
	case bytecode.OP_LOADFALSE:
		regs[a].setBool(false)
		return pc, false, false, nil
	case bytecode.OP_LFALSESKIP:
		regs[a].setBool(false)
		return pc + 1, false, false, nil
	case bytecode.OP_LOADTRUE:
		regs[a].setBool(true)
		return pc, false, false, nil
	case bytecode.OP_LOADNIL:
		b := int(uint8(w >> bytecode.PosB))
		for i := 0; i <= b; i++ {
			regs[uint8(int(a)+i)].setNil()
		}
		return pc, false, false, nil
	case bytecode.OP_ADDI:
		rb := regs[uint8(w>>bytecode.PosB)]
		sc := int64(w.SC())
		if rb.isInt() {
			regs[a].setInt(rb.intVal() + sc)
			return pc + 1, false, false, nil
		}
		if rb.IsFloat() {
			regs[a].setFloat(rb.floatVal() + float64(sc))
			return pc + 1, false, false, nil
		}
		return pc, false, false, nil
	case bytecode.OP_ADDK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if BothInt(rb, kc) {
			regs[a].setInt(rb.intVal() + kc.intVal())
			return pc + 1, false, false, nil
		}
		if BothFloat(rb, kc) {
			regs[a].setFloat(rb.floatVal() + kc.floatVal())
			return pc + 1, false, false, nil
		}
	case bytecode.OP_SUBK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if BothInt(rb, kc) {
			regs[a].setInt(rb.intVal() - kc.intVal())
			return pc + 1, false, false, nil
		}
		if BothFloat(rb, kc) {
			regs[a].setFloat(rb.floatVal() - kc.floatVal())
			return pc + 1, false, false, nil
		}
	case bytecode.OP_MULK:
		rb, kc := regs[uint8(w>>bytecode.PosB)], ev.consts[uint8(w>>bytecode.PosC)]
		if BothInt(rb, kc) {
			regs[a].setInt(rb.intVal() * kc.intVal())
			return pc + 1, false, false, nil
		}
		if BothFloat(rb, kc) {
			regs[a].setFloat(rb.floatVal() * kc.floatVal())
			return pc + 1, false, false, nil
		}
	case bytecode.OP_ADD:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if BothInt(rb, rc) {
			regs[a].setInt(rb.intVal() + rc.intVal())
			return pc + 1, false, false, nil
		}
		if BothFloat(rb, rc) {
			regs[a].setFloat(rb.floatVal() + rc.floatVal())
			return pc + 1, false, false, nil
		}
	case bytecode.OP_SUB:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if BothInt(rb, rc) {
			regs[a].setInt(rb.intVal() - rc.intVal())
			return pc + 1, false, false, nil
		}
		if BothFloat(rb, rc) {
			regs[a].setFloat(rb.floatVal() - rc.floatVal())
			return pc + 1, false, false, nil
		}
	case bytecode.OP_MUL:
		rb, rc := regs[uint8(w>>bytecode.PosB)], regs[uint8(w>>bytecode.PosC)]
		if BothInt(rb, rc) {
			regs[a].setInt(rb.intVal() * rc.intVal())
			return pc + 1, false, false, nil
		}
		if BothFloat(rb, rc) {
			regs[a].setFloat(rb.floatVal() * rc.floatVal())
			return pc + 1, false, false, nil
		}
	case bytecode.OP_UNM:
		rb := regs[uint8(w>>bytecode.PosB)]
		if rb.isInt() {
			regs[a].setInt(-rb.intVal())
			return pc, false, false, nil
		}
		if rb.IsFloat() {
			regs[a].setFloat(-rb.floatVal())
			return pc, false, false, nil
		}
	case bytecode.OP_NOT:
		regs[a].setBool(regs[uint8(w>>bytecode.PosB)].isFalsy())
		return pc, false, false, nil
	case bytecode.OP_JMP:
		return pc + w.SJ(), false, false, nil
	case bytecode.OP_LT:
		ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
		if BothInt(ra, rb) {
			if (ra.intVal() < rb.intVal()) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
		if BothFloat(ra, rb) {
			if (ra.floatVal() < rb.floatVal()) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
	case bytecode.OP_LE:
		ra, rb := regs[a], regs[uint8(w>>bytecode.PosB)]
		if BothInt(ra, rb) {
			if (ra.intVal() <= rb.intVal()) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
		if BothFloat(ra, rb) {
			if (ra.floatVal() <= rb.floatVal()) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
	case bytecode.OP_EQI:
		ra := regs[a]
		im := int64(w.SB())
		var cond bool
		if ra.isInt() {
			cond = ra.intVal() == im
		} else if ra.IsFloat() {
			cond = ra.floatVal() == float64(im)
		}
		if cond != w.K() {
			return pc + 1, false, false, nil
		}
		return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
	case bytecode.OP_LTI:
		ra, im := regs[a], int64(w.SB())
		if ra.isInt() {
			if (ra.intVal() < im) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
		if ra.IsFloat() {
			if (ra.floatVal() < float64(im)) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
	case bytecode.OP_LEI:
		ra, im := regs[a], int64(w.SB())
		if ra.isInt() {
			if (ra.intVal() <= im) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
		if ra.IsFloat() {
			if (ra.floatVal() <= float64(im)) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
	case bytecode.OP_GTI:
		ra, im := regs[a], int64(w.SB())
		if ra.isInt() {
			if (ra.intVal() > im) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
		if ra.IsFloat() {
			if (ra.floatVal() > float64(im)) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
	case bytecode.OP_GEI:
		ra, im := regs[a], int64(w.SB())
		if ra.isInt() {
			if (ra.intVal() >= im) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
		if ra.IsFloat() {
			if (ra.floatVal() >= float64(im)) != w.K() {
				return pc + 1, false, false, nil
			}
			return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
		}
	case bytecode.OP_TEST:
		if regs[a].isFalsy() == w.K() {
			return pc + 1, false, false, nil
		}
		return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
	case bytecode.OP_TESTSET:
		rb := regs[uint8(w>>bytecode.PosB)]
		if rb.isFalsy() == w.K() {
			return pc + 1, false, false, nil
		}
		regs[a] = rb
		return pc + 1 + ev.insns.at(pc).SJ(), false, false, nil
	case bytecode.OP_FORLOOP:
		if regs[a+1].isInt() {
			if regs[a].isInt() && regs[a+2].isInt() {
				cnt := uint64(regs[a].intVal())
				if cnt > 0 {
					regs[a].setInt(int64(cnt - 1))
					regs[a+2].setInt(regs[a+2].intVal() + regs[a+1].intVal())
					pc -= w.Bx()
				}
			}
			return pc, false, false, nil
		}
		if regs[a+1].IsFloat() && regs[a].IsFloat() && regs[a+2].IsFloat() {
			step := regs[a+1].floatVal()
			idx := regs[a+2].floatVal() + step
			lim := regs[a].floatVal()
			if (step > 0 && idx <= lim) || (step <= 0 && idx >= lim) {
				regs[a+2].setFloat(idx)
				pc -= w.Bx()
			}
		}
		return pc, false, false, nil
	case bytecode.OP_TFORLOOP:
		if !regs[a+3].IsNil() {
			pc -= w.Bx()
		}
		return pc, false, false, nil
	}
	return s.stepAsmCold(th, ev, ipc, w, regs, entryDepth)
}

// leaveJIT hands the current frame back to the interpreter after a JIT exit
// when hooks became active or the JIT was disabled meanwhile, storing resumePC
// in the frame first if savePC is set. left reports whether control left the
// JIT; err is then the interpreter's result.
func (s *State) leaveJIT(th *Thread, ci, resumePC int, savePC bool, entryDepth int) (left bool, err error) {
	hooked := s.needsHookedRun(th)
	if !hooked && s.jit != nil && s.jit.enabled {
		return false, nil
	}
	if savePC {
		th.framesSlice(s.arena)[ci].pc = resumePC
	}
	if hooked {
		return true, s.runHooked(th, entryDepth)
	}
	return true, s.runFallbackNoJIT(th, entryDepth)
}
