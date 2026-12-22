package vm

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/arena"
)

// Zero-Relocation Arena Template Snapshot:
//
// Builds a Lua 5.5.1 State ONCE with selected standard libraries (LibMask) plus optional
// host setup (Preload, RequireLib, RegisterFunc, AddFS, Lua modules, metatables):
//   - All bootstrap strings live in an immutable read-only strArena (tagFrozenString,
//     shared across every cloned State, never cloned and never swept).
//   - All Tables, Shapes, Closures, ArenaProtos, ArenaNatives, mainThread, stack, frames,
//     and std file Userdatas live inside tmpl.arena with ObjRef links exclusively (ptrdata == 0).
//
// Clone() calls tmpl.arena.CloneSnapshot() to copy the active noscan []byte pages verbatim
// with ZERO pointer relocation, clones GoRefs for any custom Go callbacks, rebinds ArenaProto
// slice views if Lua chunks were loaded during setup, and binds fresh stdin/stdout/stderr
// handles when LibIO is enabled.

const (
	initFastStackCap = 320 // >= stackSlack (264) + 56 initial registers
	initFastFrameCap = 16
)

type tmplProtoDesc struct {
	proto    *bytecode.Proto
	arenaRef arena.ObjRef
	protoIdx uint32
	goBytes  int64
}

// Template is an immutable, compacted Arena snapshot of a configured Lua 5.5.1 environment.
// Multiple goroutines may call (*Template).Clone concurrently to spawn fully isolated States
// in microseconds without re-running library registration.
type Template struct {
	// Immutable read-only frozen bootstrap strings shared across cloned States.
	strArena      *arena.Arena
	frozenStrings *frozenStringTable
	tms           [tmCount]*LuaString
	nextStrID     uint64

	// Read-only Arena & GoRefs snapshots cloned per State.
	arena            *arena.Arena
	goRefs           *arena.GoRefs
	hasMutableGoRefs bool
	gcSnap           arena.CollectorSnapshot

	// Snapshot metadata copied into each cloned State (all ObjRefs remain identical!).
	mainThreadRef arena.ObjRef
	registryRef   arena.ObjRef
	stringMetaRef arena.ObjRef
	fileMetaRef   arena.ObjRef
	pkgRef        arena.ObjRef
	stdinRef      arena.ObjRef
	stdoutRef     arena.ObjRef
	stderrRef     arena.ObjRef
	defaultInput  Value
	defaultOutput Value
	typeMetaRefs  [9]arena.ObjRef
	openedLibs    LibMask
	pkgAllowOS    bool
	fsSearchers   int
	protoEpoch    uint64
	nextDictGen   uint64
	extraMemBytes int64
	cloneInitLive int64 // exact per-State initial Live bytes on Clone (excludes shared frozen data)
	cloneInitMeta int64 // exact per-State initial Metadata bytes on Clone (excludes shared frozen data)

	protos       []*tmplProtoDesc
	freeProtoIDs []uint32

	shapes         shapeRegistry
	twups          arena.ObjRef
	warnOn         bool
	immUpvalTokens map[uint32][]uint64

	natives           nativeRegistry
	lastUpvalTokenID  uint64
	builtinNext       *NativeFunc
	builtinIPairsIter *NativeFunc
}

var (
	stdTmplAllOnce sync.Once
	stdTmplAll     *Template

	stdTmplMu    sync.RWMutex
	stdTmplCache = make(map[LibMask]*Template, 8)
)

const maxCachedLibTemplates = 32

func getStdTemplate(mask LibMask) *Template {
	mask = normalizeLibMask(mask)
	if mask == LibAll {
		stdTmplAllOnce.Do(func() {
			t, err := BuildTemplate(LibAll, 0, nil, nil)
			if err != nil {
				panic(err)
			}
			stdTmplAll = t
		})
		return stdTmplAll
	}
	stdTmplMu.RLock()
	if t, ok := stdTmplCache[mask]; ok {
		stdTmplMu.RUnlock()
		return t
	}
	stdTmplMu.RUnlock()

	t, err := BuildTemplate(mask, 0, nil, nil)
	if err != nil {
		panic(err)
	}
	stdTmplMu.Lock()
	if existing, ok := stdTmplCache[mask]; ok {
		stdTmplMu.Unlock()
		return existing
	}
	if len(stdTmplCache) < maxCachedLibTemplates {
		stdTmplCache[mask] = t
	}
	stdTmplMu.Unlock()
	return t
}

// BuildTemplate constructs a fresh bootstrap State with the selected standard libraries,
// optional construction-time memory limit (<= 0 disables), and optional MemoryResource
// (nil uses Go's default heap), runs optional host setup (e.g. Preload, RequireLib,
// RegisterFunc, AddFS, Lua modules), collects temporary setup garbage, freezes bootstrap
// strings, and compacts the Arena snapshot into a concurrency-safe reusable *Template
// holding zero references to any caller MemoryResource.
func BuildTemplate(mask LibMask, memLimit int64, memRes MemoryResource, setup func(*State) error) (*Template, error) {
	b, err := newBootstrapStateWithLibs(mask, memLimit, memRes)
	if err != nil {
		return nil, err
	}
	if setup != nil {
		if err := setup(b); err != nil {
			b.Close()
			if isMemError(err) {
				return nil, newOutOfMemoryError()
			}
			return nil, err
		}
		if b.IsClosed() {
			return nil, ErrStateClosed
		}
		if err := b.ConsumeMemErr(); err != nil {
			b.Close()
			return nil, newOutOfMemoryError()
		}
		b.compactOpenFiles()
		if n := len(b.openFiles); n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d open file handle(s); close files before finalizing template", n)
		}
		if n := b.pinnedRootCount(); n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d pinned Handle(s); release pins before finalizing template", n)
		}
		if th := b.cur(); th != nil && (th.nframe != 0 || th.hookMask != 0 || th.hostHookRef != arena.NullGoHandle || th.tbclist != tbcEmpty || th.topScopeID != 0 || th.deferredStacks != arena.NullRef) {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left active call frames, close scopes, or debug hooks")
		}
		// Normalize GC to incremental mode and collect temporary setup garbage while keeping
		// the setup memory limit active through CollectFull and any validation-failure Close()
		// finalizers (matching PUC-Rio lgc.c:GCTM). The limit is only cleared after all checks
		// that can reject and close b have passed, right before GoRefs.Shrink and FreezeBootstrap.
		b.closeJIT()
		if _, err := b.SetGCMode(GCIncremental); err != nil {
			b.Close()
			return nil, err
		}
		if err := b.CollectFull(); err != nil {
			b.Close()
			return nil, err
		}
		if b.IsClosed() {
			return nil, ErrStateClosed
		}
		b.compactOpenFiles()
		if n := len(b.openFiles); n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d open file handle(s) after GC", n)
		}
		if n := b.pinnedRootCount(); n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d pinned Handle(s) after GC", n)
		}
		if th := b.cur(); th != nil && (th.nframe != 0 || th.hookMask != 0 || th.hostHookRef != arena.NullGoHandle || th.tbclist != tbcEmpty || th.topScopeID != 0 || th.deferredStacks != arena.NullRef) {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left active call frames, close scopes, or debug hooks after GC")
		}
	}
	gcSnap := b.collector.Snapshot()
	liveLongs, hasHook := scanTemplateObjects(b, gcSnap)
	if hasHook {
		b.Close()
		return nil, fmt.Errorf("moelua: template setup left active debug hook on a coroutine")
	}

	// All validation checks that can reject and Close(b) have passed. Lift the memory limit
	// and restore Go's default heap so GoRefs.Shrink can reclaim high-water slots and
	// FreezeBootstrap can allocate read-only frozen string bucket tables without touching
	// caller MemoryResources; CompactSnapshot subsequently returns all remaining custom blocks.
	b.SetMemoryLimit(0)
	_, _ = b.SetMemoryResource(nil)
	if setup != nil {
		b.goRefs.Shrink()
	}

	liveStdFile := func(ref arena.ObjRef) (arena.ObjRef, *luaFile) {
		if ref == arena.NullRef || !b.arena.IsLive(ref) || b.arena.Header(ref).Kind != gcKindUserdata {
			return arena.NullRef, nil
		}
		u := arena.AsSmall[Userdata](b.arena, ref)
		if u.dataRef.IsNull() {
			return arena.NullRef, nil
		}
		lf, ok := b.goRefs.GetAs[*luaFile](u.dataRef)
		if !ok || lf == nil || !lf.isStd {
			return arena.NullRef, nil
		}
		return ref, lf
	}
	stdinRef, stdinLF := liveStdFile(b.stdinRef)
	stdoutRef, stdoutLF := liveStdFile(b.stdoutRef)
	stderrRef, stderrLF := liveStdFile(b.stderrRef)

	// Snapshot GoRefs, flushing buffered std stream writers, clearing the three std stream
	// slots in tmplGoRefs (so Clone rebinds fresh os.Stdin/os.Stdout/os.Stderr wrappers),
	// and detaching mutable built-in payloads.
	hasMutableGoRefs := false
	var clonedGMatchCount int64
	tmplGoRefs := b.goRefs.CloneWith(func(v any) any {
		switch x := v.(type) {
		case *gmatchState:
			hasMutableGoRefs = true
			if x == nil {
				return nil
			}
			clonedGMatchCount++
			return &gmatchState{
				it:     x.it.CloneDetached(),
				srcLen: x.srcLen,
			}
		case *luaFile:
			if x != nil && x.isStd {
				if x.w != nil {
					_ = x.flushWriter()
				}
				if x == stdinLF || x == stdoutLF || x == stderrLF {
					return nil
				}
				hasMutableGoRefs = true
				return &luaFile{f: x.f, isStd: true}
			}
			hasMutableGoRefs = true
			return closedLuaFile
		default:
			return v
		}
	})

	// Capture surviving boundProto descriptors (non-empty when setup defined Lua closures).
	// Shared *bytecode.Proto values are owned immutably by the Template, so each cloned State
	// only accounts its per-State boundProto wrapper (boundProtoStructBytes) rather than
	// double-counting the shared bytecode across clones.
	var protos []*tmplProtoDesc
	var liveProtoCount int64
	if len(b.protos) > 1 {
		protos = make([]*tmplProtoDesc, len(b.protos))
		for i := 1; i < len(b.protos); i++ {
			if bp := b.protos[i]; bp != nil {
				liveProtoCount++
				protos[i] = &tmplProtoDesc{
					proto:    bp.proto,
					arenaRef: bp.arenaRef,
					protoIdx: bp.protoIdx,
					goBytes:  boundProtoStructBytes,
				}
			}
		}
	}
	tmplExtraMemBytes := liveProtoCount*boundProtoStructBytes + clonedGMatchCount*gmatchStateBytes

	// Capture metamethod ObjRefs BEFORE FreezeBootstrap compacts and releases any custom
	// bootstrap MemoryResource pages so tms rebinding never reads freed backing memory.
	var tmRefs [tmCount]arena.ObjRef
	for i := range tmCount {
		if b.intern.tms[i] != nil {
			tmRefs[i] = b.intern.tms[i].self
		}
	}
	// Freeze all bootstrap strings and buckets into the template's read-only string arena
	// and compact both snapshot arenas so Clone() copies one flat slab with zero pointer relocation.
	strArena, frozenStrings, err := b.intern.FreezeBootstrap(liveLongs)
	if err != nil {
		b.Close()
		return nil, err
	}
	var tms [tmCount]*LuaString
	for i := range tmCount {
		if tmRefs[i] != arena.NullRef {
			tms[i] = arena.AsFast[LuaString](strArena, tmRefs[i])
		}
	}
	b.arena.CompactSnapshot()
	b.arena.UnbindLedger()
	b.goRefs.UnbindLedger()
	b.closeJIT()
	b.detachHost()

	natives := b.natives.freeze()
	tmplImmUpvalTokens := cloneUpvalTokens(b.immUpvalTokens)
	cloneInitLive := b.arena.AllocBytes() + tmplExtraMemBytes
	var cloneProtoMeta int64
	if len(protos) > 1 {
		cloneProtoMeta = int64(len(protos))*boundProtoPtrBytes + int64(len(protos)-1)*protoFreeIDBytes
	}
	cloneInitMeta := b.arena.CloneSnapshotMetaBytes() + tmplGoRefs.CloneMetadataBytes() + cloneProtoMeta + immUpvalTokensMetaBytes(tmplImmUpvalTokens)
	tmpl := &Template{
		natives:           natives,
		lastUpvalTokenID:  b.lastUpvalTokenID,
		strArena:          strArena,
		frozenStrings:     frozenStrings,
		tms:               tms,
		nextStrID:         b.intern.nextID,
		arena:             b.arena,
		goRefs:            tmplGoRefs,
		hasMutableGoRefs:  hasMutableGoRefs,
		gcSnap:            gcSnap,
		mainThreadRef:     b.mainThreadRef,
		registryRef:       b.registryRef,
		stringMetaRef:     b.stringMetaRef,
		fileMetaRef:       b.fileMetaRef,
		pkgRef:            b.pkgRef,
		stdinRef:          stdinRef,
		stdoutRef:         stdoutRef,
		stderrRef:         stderrRef,
		defaultInput:      b.defaultInput,
		defaultOutput:     b.defaultOutput,
		typeMetaRefs:      b.typeMetaRefs,
		openedLibs:        b.openedLibs,
		pkgAllowOS:        b.pkgAllowOS,
		fsSearchers:       b.fsSearchers,
		protoEpoch:        b.protoEpoch,
		nextDictGen:       b.nextDictGen,
		extraMemBytes:     tmplExtraMemBytes,
		cloneInitLive:     cloneInitLive,
		cloneInitMeta:     cloneInitMeta,
		protos:            protos,
		freeProtoIDs:      slices.Clone(b.freeProtoIDs),
		shapes:            b.shapes,
		twups:             b.twups,
		warnOn:            b.warnOn,
		immUpvalTokens:    tmplImmUpvalTokens,
		builtinNext:       b.builtinNext,
		builtinIPairsIter: b.builtinIPairsIter,
	}
	// Mark bootstrap State closed and detach transferred snapshot buffers so any
	// escaped setup reference cannot mutate the immutable Template.
	b.collector = nil
	b.arena = nil
	b.goRefs = nil
	return tmpl, nil
}

// Clone instantiates an isolated Lua 5.5.1 State from tmpl via zero-relocation Arena copy,
// enforcing memLimit (> 0) across per-State private clone allocations (excluding shared
// frozen Template data) and routing per-State Arena backing blocks through memRes
// (nil uses Go's default heap). Safe to call concurrently.
func (tmpl *Template) Clone(noEnv bool, memLimit int64, memRes MemoryResource) (*State, error) {
	if tmpl == nil {
		return nil, fmt.Errorf("moelua: nil template")
	}
	initMeta := tmpl.cloneInitMeta
	if memRes != nil {
		initMeta += tmpl.arena.CloneSnapshotMetaBytesWithResource(true) - tmpl.arena.CloneSnapshotMetaBytes()
	}
	if memLimit > 0 && tmpl.cloneInitLive+initMeta > memLimit {
		return nil, newOutOfMemoryError()
	}
	a, err := tmpl.arena.CloneSnapshotWithResource(memRes)
	if err != nil {
		return nil, newOutOfMemoryError()
	}

	var protos []*boundProto
	var freeProtoIDs []uint32
	if len(tmpl.protos) > 1 {
		protos = make([]*boundProto, len(tmpl.protos))
		freeProtoIDs = make([]uint32, len(tmpl.freeProtoIDs), len(protos)-1)
		copy(freeProtoIDs, tmpl.freeProtoIDs)
		for i := 1; i < len(tmpl.protos); i++ {
			tp := tmpl.protos[i]
			if tp == nil {
				continue
			}
			ap := arena.AsSmall[ArenaProto](a, tp.arenaRef)
			var consts []Value
			if ap.constsRef != arena.NullRef && ap.nConsts > 0 {
				consts = arena.SliceFast[Value](a, ap.constsRef, 0, int(ap.nConsts))
			}
			var ic []ICEntry
			if ap.icRef != arena.NullRef && ap.nIC > 0 {
				ic = arena.SliceFast[ICEntry](a, ap.icRef, 0, int(ap.nIC))
				clear(ic)
			}
			var sub []arena.ObjRef
			if ap.subRef != arena.NullRef && ap.nSub > 0 {
				sub = arena.SliceFast[arena.ObjRef](a, ap.subRef, 0, int(ap.nSub))
			}
			protos[i] = &boundProto{
				proto:     tp.proto,
				insns:     codeOf(tp.proto.Code),
				consts:    consts,
				icSlots:   tp.proto.ICSlot,
				ic:        ic,
				sub:       sub,
				arenaRef:  tp.arenaRef,
				protoIdx:  tp.protoIdx,
				goBytes:   tp.goBytes,
				numParams: tp.proto.NumParams,
				maxStack:  tp.proto.MaxStackSize,
				isVararg:  tp.proto.IsVararg(),
			}
		}
	}

	s := &State{
		natives:          tmpl.natives,
		lastUpvalTokenID: tmpl.lastUpvalTokenID,
		arena:            a,
		hasMemResource:   memRes != nil,
		allocGuarded:     memRes != nil,
		mainThreadRef:    tmpl.mainThreadRef,
		curRef:           tmpl.mainThreadRef,
		registryRef:      tmpl.registryRef,
		stringMetaRef:    tmpl.stringMetaRef,
		fileMetaRef:      tmpl.fileMetaRef,
		pkgRef:           tmpl.pkgRef,
		stdinRef:         tmpl.stdinRef,
		stdoutRef:        tmpl.stdoutRef,
		stderrRef:        tmpl.stderrRef,
		typeMetaRefs:     tmpl.typeMetaRefs,
		openedLibs:       tmpl.openedLibs,
		pkgAllowOS:       tmpl.pkgAllowOS,
		fsSearchers:      tmpl.fsSearchers,
		protoEpoch:       tmpl.protoEpoch,
		nextDictGen:      tmpl.nextDictGen,
		protos:           protos,
		freeProtoIDs:     freeProtoIDs,
		extraMemBytes:    tmpl.extraMemBytes,
		intern: stringInterner{
			frozenArena: tmpl.strArena,
			frozen:      tmpl.frozenStrings,
			tms:         &tmpl.tms,
			nextID:      tmpl.nextStrID,
			seed:        newStrSeed(),
		},
		shapes:            tmpl.shapes,
		twups:             tmpl.twups,
		warnOn:            tmpl.warnOn,
		immUpvalTokens:    cloneUpvalTokens(tmpl.immUpvalTokens),
		out:               os.Stdout,
		errOut:            os.Stderr,
		startTime:         time.Now(),
		builtinNext:       tmpl.builtinNext,
		builtinIPairsIter: tmpl.builtinIPairsIter,
	}
	var goRefs *arena.GoRefs
	if tmpl.hasMutableGoRefs {
		goRefs = tmpl.goRefs.CloneWith(func(v any) any {
			switch x := v.(type) {
			case *gmatchState:
				if x == nil {
					return nil
				}
				return &gmatchState{
					it:     x.it.Clone(),
					srcLen: x.srcLen,
				}
			case *luaFile:
				if x != nil && x.isStd {
					return &luaFile{f: x.f, isStd: true}
				}
				return closedLuaFile
			default:
				return v
			}
		})
	} else {
		goRefs = tmpl.goRefs.Clone()
	}
	s.goRefs = goRefs

	s.mem.Init(a.AllocBytes()+tmpl.extraMemBytes, a.MetadataBytes()+goRefs.MetadataBytes()+s.vmMetadataBytes())
	if memLimit > 0 {
		s.setMemoryLimit(memLimit)
	}
	a.BindLedger(&s.mem)
	goRefs.BindLedger(&s.mem)
	s.mem.BindEmergencyGC(s)
	s.initCollector()
	s.collector.RestoreSnapshot(tmpl.gcSnap)
	s.gcCheckArmed = false
	s.seedRNG(makeRandomSeed(s), 0)

	// Rebind fresh *luaFile wrappers into the pre-allocated std stream GoRefs slots
	// when LibIO is present in tmpl, preserving setup's default input/output streams.
	for _, std := range [3]struct {
		ref arena.ObjRef
		f   *os.File
	}{
		{tmpl.stdinRef, os.Stdin},
		{tmpl.stdoutRef, os.Stdout},
		{tmpl.stderrRef, os.Stderr},
	} {
		if std.ref != arena.NullRef {
			goRefs.Set(arena.AsSmall[Userdata](a, std.ref).dataRef, &luaFile{f: std.f, isStd: true})
		}
	}
	s.defaultInput = tmpl.defaultInput
	s.defaultOutput = tmpl.defaultOutput
	s.mem.SetReady(true)

	if !noEnv {
		if !s.isNoEnv() {
			if err := s.applyPackageEnv(); err != nil {
				s.Close()
				if isMemError(err) {
					return nil, newOutOfMemoryError()
				}
				return nil, err
			}
		}
	} else {
		if err := s.SetNoEnv(); err != nil {
			s.Close()
			if isMemError(err) {
				return nil, newOutOfMemoryError()
			}
			return nil, err
		}
	}
	return s, nil
}

// SetNoEnv marks this State to ignore LUA_PATH/LUA_CPATH environment variables (LUA_NOENV).
func (s *State) SetNoEnv() error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	if s.isNoEnv() {
		return nil
	}
	reg := s.registry()
	if reg == nil {
		return fmt.Errorf("moelua: registry unavailable")
	}
	return s.rawSetStrVal(reg, "LUA_NOENV", TrueValue())
}

// ApplyPackageEnv applies LUA_PATH_5_5/LUA_PATH and LUA_CPATH_5_5/LUA_CPATH to package
// (when OS package searchers are enabled and LUA_NOENV is unset) and enables environment
// application if LibPackage is subsequently opened during template setup.
func (s *State) ApplyPackageEnv() error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	s.applyEnvInSetup = true
	if !s.isNoEnv() {
		return s.applyPackageEnv()
	}
	return nil
}

// scanTemplateObjects walks live bootstrap GC objects to detect any thread with an active
// Lua or host debug hook and collect live long strings reachable from the template.
func scanTemplateObjects(b *State, snap arena.CollectorSnapshot) ([]arena.ObjRef, bool) {
	bootArena := b.intern.bootArena
	var seen map[arena.ObjRef]struct{}
	var liveLongs []arena.ObjRef
	visit := func(v Value) {
		if v.tag != tagFrozenString {
			return
		}
		ref := v.Ref()
		ls := arena.AsFast[LuaString](bootArena, ref)
		if ls.IsShort() {
			return
		}
		if seen == nil {
			seen = make(map[arena.ObjRef]struct{}, 8)
		}
		if _, dup := seen[ref]; dup {
			return
		}
		seen[ref] = struct{}{}
		liveLongs = append(liveLongs, ref)
	}
	visitSlice := func(vs []Value) {
		for _, v := range vs {
			visit(v)
		}
	}
	visit(b.defaultInput)
	visit(b.defaultOutput)
	a := b.arena
	for _, head := range [3]arena.ObjRef{snap.AllGC, snap.FinObj, snap.FixedGC} {
		for ref := head; ref != arena.NullRef; ref = a.Header(ref).Next {
			switch a.Header(ref).Kind {
			case gcKindTable:
				t := arena.AsSmall[Table](a, ref)
				if t.arrKind == arrGeneric && t.arrLen > 0 {
					visitSlice(t.arrValSlice(a))
				}
				visitSlice(t.slotsSlice(a))
				if t.hasHash() {
					h := arena.AsSmall[tableHash](a, t.storageRef)
					for _, nd := range h.nodesSlice(a) {
						if nd.key.IsNil() {
							continue
						}
						visit(nd.key)
						if !nd.val.IsNil() {
							visit(nd.val)
						}
					}
				}
			case gcKindUpvalue:
				uv := arena.AsSmall[Upvalue](a, ref)
				if uv.ownerRef == arena.NullRef {
					visit(uv.closed)
				}
			case gcKindNative:
				visitSlice(arena.AsSmall[ArenaNative](a, ref).upvalsSlice(a))
			case gcKindUserdata:
				u := arena.AsSmall[Userdata](a, ref)
				visitSlice(u.uvalsSlice(a))
				visitSlice(u.gcRefsSlice(a))
			case gcKindThread:
				th := arena.AsSmall[Thread](a, ref)
				if th.hasHook() {
					return nil, true
				}
				frames := th.framesSlice(a)
				lim := th.top
				for i := range th.nframe {
					cf := &frames[i]
					if cf.clRef != arena.NullRef {
						cl := arena.AsSmall[Closure](a, cf.clRef)
						if end := cf.base + int(b.boundProtoOf(cl).maxStack); end > lim {
							lim = end
						}
					}
					visit(cf.closeErr)
					visit(cf.nativeFn)
				}
				visit(th.errObj)
				visit(th.hook)
				stack := th.stackSlice(a)
				if lim > len(stack) {
					lim = len(stack)
				}
				visitSlice(stack[:lim])
				for uvRef := th.openUpval; uvRef != arena.NullRef; {
					uv := arena.AsSmall[Upvalue](a, uvRef)
					if idx := int(uv.stackIdx); idx >= lim && idx < len(stack) {
						visit(stack[idx])
					}
					uvRef = uv.openNext()
				}
				if maxTBC := int(th.tbclist); maxTBC >= lim {
					deltas := th.tbcDeltas(a)
					for idx := maxTBC; idx >= lim; idx = prevTBC(deltas, idx) {
						if idx < len(stack) {
							visit(stack[idx])
						}
					}
				}
			case gcKindProto:
				ap := arena.AsSmall[ArenaProto](a, ref)
				if ap.constsRef != arena.NullRef {
					visitSlice(arena.SliceFast[Value](a, ap.constsRef, 0, int(ap.nConsts)))
				}
			}
		}
	}
	return liveLongs, false
}

func cloneUpvalTokens(src map[uint32][]uint64) map[uint32][]uint64 {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[uint32][]uint64, len(src))
	for k, v := range src {
		if len(v) > 0 {
			cp := make([]uint64, len(v))
			copy(cp, v)
			dst[k] = cp
		} else {
			dst[k] = nil
		}
	}
	return dst
}

func cloneFromStdTemplate(mask LibMask, noEnv bool, memLimit int64, memRes MemoryResource) (*State, error) {
	return getStdTemplate(mask).Clone(noEnv, memLimit, memRes)
}

const (
	defaultLuaPath  = "./?.lua;./?/init.lua"
	defaultLuaCPath = "./?.so;/usr/local/lib/lua/5.5/?.so"
)

// applyPackageEnv applies LUA_PATH_5_5 / LUA_PATH and LUA_CPATH_5_5 / LUA_CPATH
// with Lua 5.5 ';;' default-path substitution. Fast no-op when OS package is disabled
// or env vars are unset.
func (s *State) applyPackageEnv() error {
	if !s.pkgAllowOS {
		return nil
	}
	return s.applyPackageEnvTo(s.pkgTbl())
}

func (s *State) applyPackageEnvTo(pkg *Table) error {
	if pkg == nil {
		return nil
	}
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)

	prepareField := func(field, verEnv, baseEnv, dflt string) (key, val *LuaString, ok bool, err error) {
		val, ok, err = s.internPackageEnvPath(verEnv, baseEnv, dflt)
		if err != nil || !ok {
			return nil, nil, false, err
		}
		if err = s.PinTemp(StringValue(val)); err != nil {
			return nil, nil, false, err
		}
		key, err = s.InternKey(field)
		if err != nil {
			return nil, nil, false, err
		}
		if err = s.PinTemp(StringValue(key)); err != nil {
			return nil, nil, false, err
		}
		return key, val, true, nil
	}

	pathKey, pathVal, hasPath, err := prepareField("path", "LUA_PATH_5_5", "LUA_PATH", defaultLuaPath)
	if err != nil {
		return err
	}
	cpathKey, cpathVal, hasCPath, err := prepareField("cpath", "LUA_CPATH_5_5", "LUA_CPATH", defaultLuaCPath)
	if err != nil {
		return err
	}

	prevPath := NilValue()
	if hasPath {
		prevPath = pkg.RawGetStr(s, pathKey)
		if !prevPath.IsNil() {
			if err := s.PinTemp(prevPath); err != nil {
				return err
			}
		}
		pkg.RawSetStr(s, pathKey, StringValue(pathVal))
		if err := s.ConsumeMemErr(); err != nil {
			return err
		}
	}
	if hasCPath {
		pkg.RawSetStr(s, cpathKey, StringValue(cpathVal))
		if err := s.ConsumeMemErr(); err != nil {
			if hasPath {
				pkg.RawSetStr(s, pathKey, prevPath)
				_ = s.ConsumeMemErr()
			}
			return err
		}
	}
	return nil
}

// internPackageEnvPath resolves versioned/unversioned package env variables and interns
// the expanded path under the VM temporary memory budget (matching loadlib.c:setpath).
func (s *State) internPackageEnvPath(verEnv, baseEnv, dflt string) (*LuaString, bool, error) {
	val, ok := os.LookupEnv(verEnv)
	if !ok {
		val, ok = os.LookupEnv(baseEnv)
		if !ok {
			return nil, false, nil
		}
	}
	ls, err := s.internExpandedPath(val, dflt)
	return ls, err == nil, err
}

func (s *State) internExpandedPath(val, dflt string) (*LuaString, error) {
	idx := strings.Index(val, ";;")
	if idx < 0 {
		return s.Intern(val)
	}
	totalLen := len(dflt)
	if idx > 0 {
		totalLen += idx + 1
	}
	if idx+2 < len(val) {
		totalLen += 1 + (len(val) - (idx + 2))
	}
	if totalLen > maxLuaStringLen {
		return nil, s.memError()
	}
	var tmp tempMemTracker
	defer tmp.release(s)
	if err := tmp.set(s, int64(totalLen)); err != nil {
		return nil, err
	}
	var sb strings.Builder
	sb.Grow(totalLen)
	if idx > 0 {
		sb.WriteString(val[:idx])
		sb.WriteByte(';')
	}
	sb.WriteString(dflt)
	if idx+2 < len(val) {
		sb.WriteByte(';')
		sb.WriteString(val[idx+2:])
	}
	return s.Intern(sb.String())
}
