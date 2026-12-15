package vm

import (
	"fmt"
	"maps"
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
	extraMemBytes int64

	protos       []*tmplProtoDesc
	freeProtoIDs []uint32

	nextShapeID     uint64
	shapesRootRef   arena.ObjRef
	metaRoots       map[metaRootKey]arena.ObjRef
	metaTrans       map[metaTransKey]arena.ObjRef
	transShapes     []arena.ObjRef
	proxyShapes     []arena.ObjRef
	hashedTables    []arena.ObjRef
	twups           arena.ObjRef
	hasDeadHashKeys bool
	warnOn          bool
	immUpvalTokens  map[uint32][]uint64

	natives               nativeRegistry
	lastUpvalTokenID      uint64
	builtinNext           *NativeFunc
	builtinIPairsIter     *NativeFunc
	builtinDebugGetInfo   *NativeFunc
	builtinDebugTraceback *NativeFunc
	builtinDebugGetLocal  *NativeFunc
	builtinDebugSetLocal  *NativeFunc
	builtinDebugSetHook   *NativeFunc
	builtinCoroYield      *NativeFunc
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
			t, err := BuildTemplate(LibAll, nil)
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

	t, err := BuildTemplate(mask, nil)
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
// runs optional host setup (e.g. Preload, RequireLib, RegisterFunc, AddFS, Lua modules),
// collects temporary setup garbage, freezes bootstrap strings, and compacts the Arena
// snapshot into a concurrency-safe reusable *Template.
func BuildTemplate(mask LibMask, setup func(*State) error) (*Template, error) {
	b := newBootstrapStateWithLibs(mask)
	if setup != nil {
		if err := setup(b); err != nil {
			b.Close()
			return nil, err
		}
		if err := b.ConsumeMemErr(); err != nil {
			b.Close()
			return nil, err
		}
		b.compactOpenFiles()
		if len(b.openFiles) > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d open file handle(s); close files before finalizing template", len(b.openFiles))
		}
		if len(b.pinnedRefs) > 0 || len(b.tempRoots) > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d pinned Handle(s); release pins before finalizing template", len(b.pinnedRefs)+len(b.tempRoots))
		}
		if th := b.cur(); th != nil && (th.nframe != 0 || th.hookMask != 0 || th.hostHookRef != arena.NullGoHandle) {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left active call frames or debug hooks")
		}
		// Clear the setup memory limit and normalize GC to incremental mode before collecting
		// temporary setup garbage so CollectorSnapshot starts cleanly in GCSPause.
		b.SetMemoryLimit(0)
		b.closeJIT()
		b.collector.SetMode(arena.ModeIncremental)
		b.CollectFull()
		// A host __gc finalizer invoked by CollectFull may re-enable a memory limit;
		// clear it again before shrinking GoRefs and capturing Template snapshots so no
		// emergency GC can fire during finalization.
		b.SetMemoryLimit(0)
		b.goRefs.Shrink()
		b.compactOpenFiles()
		if len(b.openFiles) > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d open file handle(s) after GC", len(b.openFiles))
		}
		if len(b.pinnedRefs) > 0 || len(b.tempRoots) > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d pinned Handle(s) after GC", len(b.pinnedRefs)+len(b.tempRoots))
		}
		if th := b.cur(); th != nil && (th.nframe != 0 || th.hookMask != 0 || th.hostHookRef != arena.NullGoHandle) {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left active call frames or debug hooks after GC")
		}
	}

	// Clear template GoRefs payloads on std file Userdatas (keeping their live slots)
	// so each cloned State binds fresh os.Stdin/os.Stdout/os.Stderr wrappers without
	// allocating new slots or retaining template-owned *luaFile instances.
	clearStdFileRef := func(ref arena.ObjRef) arena.ObjRef {
		if ref == arena.NullRef || !b.arena.IsLive(ref) || b.arena.Header(ref).Kind != gcKindUserdata {
			return arena.NullRef
		}
		u := arena.AsSmall[Userdata](b.arena, ref)
		if u.dataRef.IsNull() {
			return arena.NullRef
		}
		lf, ok := b.goRefs.GetAs[*luaFile](u.dataRef)
		if !ok || lf == nil || !lf.isStd {
			return arena.NullRef
		}
		if lf.w != nil {
			_ = lf.flushWriter()
			b.subExtraMem(int64(lf.w.Size()))
		}
		b.goRefs.Set(u.dataRef, nil)
		return ref
	}
	stdinRef := clearStdFileRef(b.stdinRef)
	stdoutRef := clearStdFileRef(b.stdoutRef)
	stderrRef := clearStdFileRef(b.stderrRef)

	// Snapshot GoRefs, detaching bootstrap State references from mutable built-in payloads
	// (such as *gmatchState) and recording whether Clone() must clone per-State payloads.
	hasMutableGoRefs := false
	hasHostHook := false
	tmplGoRefs := b.goRefs.CloneWith(func(v any) any {
		switch x := v.(type) {
		case HostHookFunc:
			hasHostHook = true
			return nil
		case *gmatchState:
			hasMutableGoRefs = true
			if x == nil {
				return nil
			}
			return &gmatchState{
				it:     x.it.CloneDetached(),
				srcLen: x.srcLen,
			}
		case *luaFile:
			hasMutableGoRefs = true
			if x != nil && x.isStd {
				if x.w != nil {
					_ = x.flushWriter()
					b.subExtraMem(int64(x.w.Size()))
				}
				return &luaFile{f: x.f, isStd: true}
			}
			return &luaFile{closed: true}
		default:
			return v
		}
	})
	if hasHostHook {
		b.Close()
		return nil, fmt.Errorf("moelua: template setup left active host debug hook on a coroutine")
	}

	// Capture surviving boundProto descriptors (non-empty when setup defined Lua closures).
	var protos []*tmplProtoDesc
	if len(b.protos) > 1 {
		protos = make([]*tmplProtoDesc, len(b.protos))
		for i := 1; i < len(b.protos); i++ {
			if bp := b.protos[i]; bp != nil {
				protos[i] = &tmplProtoDesc{
					proto:    bp.proto,
					arenaRef: bp.arenaRef,
					protoIdx: bp.protoIdx,
					goBytes:  bp.goBytes,
				}
			}
		}
	}

	gcSnap := b.collector.Snapshot()
	liveLongs := collectReachableFrozenLongs(b, gcSnap)

	// Freeze all bootstrap strings and buckets into the template's read-only string arena
	// and compact both snapshot arenas so Clone() copies one flat slab with zero pointer relocation.
	strArena, frozenStrings, err := b.intern.FreezeBootstrap(liveLongs)
	if err != nil {
		b.Close()
		return nil, err
	}
	var tms [tmCount]*LuaString
	for i := range tmCount {
		if b.intern.tms[i] != nil {
			tms[i] = arena.AsFast[LuaString](strArena, b.intern.tms[i].self)
		}
	}
	b.arena.CompactSnapshot()
	b.arena.UnbindLedger()
	b.goRefs.UnbindLedger()
	b.closeJIT()
	b.SetHost(nil)

	natives := b.natives.clone()
	return &Template{
		natives:               natives,
		lastUpvalTokenID:      b.lastUpvalTokenID,
		strArena:              strArena,
		frozenStrings:         frozenStrings,
		tms:                   tms,
		nextStrID:             b.intern.nextID,
		arena:                 b.arena,
		goRefs:                tmplGoRefs,
		hasMutableGoRefs:      hasMutableGoRefs,
		gcSnap:                gcSnap,
		mainThreadRef:         b.mainThreadRef,
		registryRef:           b.registryRef,
		stringMetaRef:         b.stringMetaRef,
		fileMetaRef:           b.fileMetaRef,
		pkgRef:                b.pkgRef,
		stdinRef:              stdinRef,
		stdoutRef:             stdoutRef,
		stderrRef:             stderrRef,
		defaultInput:          b.defaultInput,
		defaultOutput:         b.defaultOutput,
		typeMetaRefs:          b.typeMetaRefs,
		openedLibs:            b.openedLibs,
		pkgAllowOS:            b.pkgAllowOS,
		fsSearchers:           b.fsSearchers,
		protoEpoch:            b.protoEpoch,
		extraMemBytes:         b.extraMemBytes,
		protos:                protos,
		freeProtoIDs:          slices.Clone(b.freeProtoIDs),
		nextShapeID:           b.shapes.nextID,
		shapesRootRef:         b.shapes.rootRef,
		metaRoots:             maps.Clone(b.shapes.metaRoots),
		metaTrans:             maps.Clone(b.shapes.metaTrans),
		transShapes:           slices.Clone(b.shapes.transShapes),
		proxyShapes:           slices.Clone(b.shapes.proxyShapes),
		hashedTables:          slices.Clone(b.hashedTables),
		twups:                 b.twups,
		hasDeadHashKeys:       b.hasDeadHashKeys,
		warnOn:                b.warnOn,
		immUpvalTokens:        cloneUpvalTokens(b.immUpvalTokens),
		builtinNext:           natives.descriptor(b.builtinNext),
		builtinIPairsIter:     natives.descriptor(b.builtinIPairsIter),
		builtinDebugGetInfo:   natives.descriptor(b.builtinDebugGetInfo),
		builtinDebugTraceback: natives.descriptor(b.builtinDebugTraceback),
		builtinDebugGetLocal:  natives.descriptor(b.builtinDebugGetLocal),
		builtinDebugSetLocal:  natives.descriptor(b.builtinDebugSetLocal),
		builtinDebugSetHook:   natives.descriptor(b.builtinDebugSetHook),
		builtinCoroYield:      natives.descriptor(b.builtinCoroYield),
	}, nil
}

// Clone instantiates an isolated Lua 5.5.1 State from tmpl via zero-relocation Arena copy.
// Safe to call concurrently from multiple goroutines.
func (tmpl *Template) Clone(noEnv bool) *State {
	a := tmpl.arena.CloneSnapshot()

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

	natives := tmpl.natives.clone()
	s := &State{
		natives:          natives,
		lastUpvalTokenID: tmpl.lastUpvalTokenID,
		arena:            a,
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
		shapes: shapeRegistry{
			nextID:      tmpl.nextShapeID,
			rootRef:     tmpl.shapesRootRef,
			metaRoots:   maps.Clone(tmpl.metaRoots),
			metaTrans:   maps.Clone(tmpl.metaTrans),
			transShapes: slices.Clone(tmpl.transShapes),
			proxyShapes: slices.Clone(tmpl.proxyShapes),
		},
		hashedTables:          slices.Clone(tmpl.hashedTables),
		twups:                 tmpl.twups,
		hasDeadHashKeys:       tmpl.hasDeadHashKeys,
		warnOn:                tmpl.warnOn,
		immUpvalTokens:        cloneUpvalTokens(tmpl.immUpvalTokens),
		nextRefID:             1,
		out:                   os.Stdout,
		errOut:                os.Stderr,
		startTime:             time.Now(),
		compilerFn:            defaultCompileFunc,
		compilerReaderFn:      defaultCompileReaderFunc,
		builtinNext:           natives.descriptor(tmpl.builtinNext),
		builtinIPairsIter:     natives.descriptor(tmpl.builtinIPairsIter),
		builtinDebugGetInfo:   natives.descriptor(tmpl.builtinDebugGetInfo),
		builtinDebugTraceback: natives.descriptor(tmpl.builtinDebugTraceback),
		builtinDebugGetLocal:  natives.descriptor(tmpl.builtinDebugGetLocal),
		builtinDebugSetLocal:  natives.descriptor(tmpl.builtinDebugSetLocal),
		builtinDebugSetHook:   natives.descriptor(tmpl.builtinDebugSetHook),
		builtinCoroYield:      natives.descriptor(tmpl.builtinCoroYield),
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
				return &luaFile{closed: true}
			default:
				return v
			}
		})
	} else {
		goRefs = tmpl.goRefs.Clone()
	}
	s.goRefs = goRefs

	s.mem.Init(a.AllocBytes()+tmpl.extraMemBytes, a.MetadataBytes()+goRefs.MetadataBytes())
	a.BindLedger(&s.mem)
	goRefs.BindLedger(&s.mem)
	s.mem.BindEmergencyGC(s)
	s.initCollector()
	s.collector.RestoreSnapshot(tmpl.gcSnap)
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
	if tmpl.stdinRef != arena.NullRef {
		s.stdinInput = userdataRefValue(tmpl.stdinRef)
	}
	s.defaultInput = tmpl.defaultInput
	s.defaultOutput = tmpl.defaultOutput

	if !noEnv {
		if !s.isNoEnv() {
			s.applyPackageEnv()
		}
	} else {
		str1, err := s.Intern("LUA_NOENV")
		if err != nil {
			s.memExceeded = true
			return s
		}
		s.registry().RawSetStr(s, str1, TrueValue())
	}
	s.mem.SetReady(true)
	return s
}

// SetNoEnv marks this State to ignore LUA_PATH/LUA_CPATH environment variables (LUA_NOENV).
func (s *State) SetNoEnv() {
	if reg := s.registry(); reg != nil {
		str2, err := s.Intern("LUA_NOENV")
		if err != nil {
			s.memExceeded = true
			return
		}
		reg.RawSetStr(s, str2, TrueValue())
	}
}

// ApplyPackageEnv applies LUA_PATH_5_5/LUA_PATH and LUA_CPATH_5_5/LUA_CPATH to package
// (when OS package searchers are enabled and LUA_NOENV is unset) and enables environment
// application if LibPackage is subsequently opened during template setup.
func (s *State) ApplyPackageEnv() {
	s.applyEnvInSetup = true
	if !s.isNoEnv() {
		s.applyPackageEnv()
	}
}

func collectReachableFrozenLongs(b *State, snap arena.CollectorSnapshot) []arena.ObjRef {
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
	visit(b.stdinInput)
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
						if nd.state == nodeEmpty {
							continue
						}
						visit(nd.key)
						if nd.state == nodeLive {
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
					visit(cf.errFunc)
					visit(cf.closeErr)
					visit(cf.nativeFn)
				}
				visit(th.errObj)
				visit(th.lastErrNative)
				visit(th.yieldNativeFn)
				visit(th.hook)
				visitSlice(th.yieldValsSlice(a))
				visitSlice(th.syncCloseSlice(a))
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
			case gcKindProto:
				ap := arena.AsSmall[ArenaProto](a, ref)
				if ap.constsRef != arena.NullRef {
					visitSlice(arena.SliceFast[Value](a, ap.constsRef, 0, int(ap.nConsts)))
				}
			}
		}
	}
	return liveLongs
}

func cloneUpvalTokens(src map[uint32][]uint64) map[uint32][]uint64 {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[uint32][]uint64, len(src))
	for k, v := range src {
		dst[k] = slices.Clone(v)
	}
	return dst
}

func cloneFromStdTemplate(mask LibMask, noEnv bool) *State {
	return getStdTemplate(mask).Clone(noEnv)
}

const (
	defaultLuaPath  = "./?.lua;./?/init.lua"
	defaultLuaCPath = "./?.so;/usr/local/lib/lua/5.5/?.so"
)

// applyPackageEnv applies LUA_PATH_5_5 / LUA_PATH and LUA_CPATH_5_5 / LUA_CPATH
// with Lua 5.5 ';;' default-path substitution. Fast no-op when OS package is disabled
// or env vars are unset.
func (s *State) applyPackageEnv() {
	if !s.pkgAllowOS {
		return
	}
	pkg := s.pkgTbl()
	if pkg == nil {
		return
	}
	if v, ok := os.LookupEnv("LUA_PATH_5_5"); ok {
		if err := s.rawSetStrStr(pkg, "path", expandDefaultPath(v, defaultLuaPath)); err != nil {
			s.memExceeded = true
			return
		}
	} else if v, ok := os.LookupEnv("LUA_PATH"); ok {
		if err := s.rawSetStrStr(pkg, "path", expandDefaultPath(v, defaultLuaPath)); err != nil {
			s.memExceeded = true
			return
		}
	}
	if v, ok := os.LookupEnv("LUA_CPATH_5_5"); ok {
		if err := s.rawSetStrStr(pkg, "cpath", expandDefaultPath(v, defaultLuaCPath)); err != nil {
			s.memExceeded = true
			return
		}
	} else if v, ok := os.LookupEnv("LUA_CPATH"); ok {
		if err := s.rawSetStrStr(pkg, "cpath", expandDefaultPath(v, defaultLuaCPath)); err != nil {
			s.memExceeded = true
			return
		}
	}
}

func expandDefaultPath(val, dflt string) string {
	idx := strings.Index(val, ";;")
	if idx < 0 {
		return val
	}
	var sb strings.Builder
	if idx > 0 {
		sb.WriteString(val[:idx])
		sb.WriteByte(';')
	}
	sb.WriteString(dflt)
	if idx+2 < len(val) {
		sb.WriteByte(';')
		sb.WriteString(val[idx+2:])
	}
	return sb.String()
}
