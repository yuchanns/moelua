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
	stdRefs       [3]arena.ObjRef
	typeMetaRefs  [9]arena.ObjRef
	openedLibs    LibMask
	protoEpoch    uint64
	nextDictGen   uint64
	extraMemBytes int64
	cloneInitLive int64 // exact per-State initial Live bytes on Clone (excludes shared frozen data)
	cloneInitMeta int64 // exact per-State initial Metadata bytes on Clone (excludes shared frozen data)

	protos       []*tmplProtoDesc
	freeProtoIDs []uint32

	shapes     shapeRegistry
	twups      arena.ObjRef
	warnMode   warnState
	strSeed    uint32
	hasSeed    bool
	hasFullPkg bool

	natives          nativeRegistry
	lastUpvalTokenID uint64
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
	return BuildTemplateWithSeed(mask, memLimit, memRes, 0, false, setup)
}

// BuildTemplateWithSeed behaves like BuildTemplate and, when hasSeed is true, initializes
// the bootstrap string hash seed to seed (matching PUC-Rio lua_newstate(f, ud, seed)).
func BuildTemplateWithSeed(mask LibMask, memLimit int64, memRes MemoryResource, seed uint32, hasSeed bool, setup func(*State) error) (*Template, error) {
	b, err := newBootstrapStateWithLibsSeed(mask, memLimit, memRes, seed, hasSeed)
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
		if err := b.consumeMemErr(); err != nil {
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
	liveLongs, extRefs, hasDisallowedThread := scanTemplateObjects(b, gcSnap)
	if hasDisallowedThread {
		b.Close()
		return nil, fmt.Errorf("moelua: template setup left active debug hook, close scope, or host continuation on a coroutine")
	}

	// All validation checks that can reject and Close(b) have passed. Lift the memory limit
	// and restore Go's default heap so external string detachment, GoRefs.Shrink, and
	// FreezeBootstrap can materialize immutable template storage without touching caller
	// MemoryResources; CompactSnapshot subsequently returns all remaining custom blocks.
	b.SetMemoryLimit(0)
	_, _ = b.SetMemoryResource(nil)
	var pendingExtReleases []externalString
	if len(extRefs) > 0 {
		var (
			extraLongs []arena.ObjRef
			derr       error
		)
		pendingExtReleases, extraLongs, derr = detachTemplateExternalStrings(b, gcSnap, extRefs)
		if derr != nil {
			b.Close()
			return nil, derr
		}
		liveLongs = append(liveLongs, extraLongs...)
		gcSnap = b.collector.Snapshot()
	}
	if setup != nil {
		b.goRefs.Shrink()
	}

	// Release any retained ReserveTempRoots buffer and transient std stream wrappers before
	// snapshotting GoRefs; cloned States get fresh per-State stdFiles wrappers.
	b.tempRootsReservePow = 0
	if b.tempRoots.ref != arena.NullRef && b.tempRoots.len == 0 {
		b.unpinTempShrinkToInline(0)
	}
	for i, lf := range b.stdFiles {
		if lf == nil {
			continue
		}
		if i >= 1 {
			_ = lf.flushWriter()
		}
		if freed := lf.memBytes(); freed > 0 {
			b.subExtraMem(freed)
		}
		lf.r = nil
		lf.w = nil
		lf.customIn = nil
	}

	liveStdRef := func(idx int, ref arena.ObjRef) arena.ObjRef {
		if ref == arena.NullRef || !b.arena.IsLive(ref) || b.arena.Header(ref).Kind != gcKindUserdata {
			return arena.NullRef
		}
		u := arena.AsSmall[Userdata](b.arena, ref)
		if !u.isInternal() || u.isBufBox() || u.dataRef.IsNull() {
			return arena.NullRef
		}
		lf, ok := b.goRefs.GetAs[*luaFile](u.dataRef)
		if !ok || lf == nil || !lf.isStd || b.stdFileIndex(lf) != idx {
			return arena.NullRef
		}
		return ref
	}
	var stdRefs [3]arena.ObjRef
	for i := range b.stdRefs {
		stdRefs[i] = liveStdRef(i, b.stdRefs[i])
	}

	// Single-pass GoRefs snapshot: tag every live std stream slot with tmplStdFile(idx)
	// while counting aliases, then clear each uniquely-owned live stdRefs[idx] slot in place
	// so Clone takes the fast slice-copy + batched [3]luaFile path without a second GoRefs
	// clone (or duplicate gmatch cloning) when setup retained multiple std stream aliases.
	var stdCounts [3]int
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
				if idx := b.stdFileIndex(x); idx >= 0 {
					stdCounts[idx]++
					return tmplStdFile(idx)
				}
			}
			hasMutableGoRefs = true
			return closedLuaFile
		default:
			return v
		}
	})
	for i, cnt := range stdCounts {
		if cnt == 1 && stdRefs[i] != arena.NullRef {
			u := arena.AsSmall[Userdata](b.arena, stdRefs[i])
			tmplGoRefs.Set(u.dataRef, nil)
		} else if cnt > 0 {
			stdRefs[i] = arena.NullRef
			hasMutableGoRefs = true
		}
	}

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
		runExtReleases(pendingExtReleases)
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
	cloneInitLive := b.arena.AllocBytes() + tmplExtraMemBytes
	var cloneProtoMeta int64
	if len(protos) > 1 {
		cloneProtoMeta = int64(len(protos))*boundProtoPtrBytes + int64(len(protos)-1)*protoFreeIDBytes
	}
	cloneInitMeta := b.arena.CloneSnapshotMetaBytes() + tmplGoRefs.CloneMetadataBytes() + cloneProtoMeta
	warnMode := b.warnMode
	if warnMode == warnStateCont {
		warnMode = warnStateOn
	}
	tmpl := &Template{
		natives:          natives,
		lastUpvalTokenID: b.lastUpvalTokenID,
		strArena:         strArena,
		frozenStrings:    frozenStrings,
		tms:              tms,
		nextStrID:        b.intern.nextID,
		arena:            b.arena,
		goRefs:           tmplGoRefs,
		hasMutableGoRefs: hasMutableGoRefs,
		gcSnap:           gcSnap,
		mainThreadRef:    b.mainThreadRef,
		registryRef:      b.registryRef,
		stringMetaRef:    b.stringMetaRef,
		stdRefs:          stdRefs,
		typeMetaRefs:     b.typeMetaRefs,
		openedLibs:       b.openedLibs,
		protoEpoch:       b.protoEpoch,
		nextDictGen:      b.nextDictGen,
		extraMemBytes:    tmplExtraMemBytes,
		cloneInitLive:    cloneInitLive,
		cloneInitMeta:    cloneInitMeta,
		protos:           protos,
		freeProtoIDs:     slices.Clone(b.freeProtoIDs),
		shapes:           b.shapes,
		twups:            b.twups,
		warnMode:         warnMode,
		strSeed:          b.intern.seed,
		hasSeed:          hasSeed,
		hasFullPkg:       b.hasFullPkg,
	}
	// Mark bootstrap State closed and detach transferred snapshot buffers so any
	// escaped setup reference cannot mutate the immutable Template, then invoke
	// surviving external string release callbacks exactly once.
	b.collector = nil
	b.arena = nil
	b.goRefs = nil
	b.warnFn = nil
	b.warnMode = warnStateOff
	b.stdFiles = [3]*luaFile{}
	runExtReleases(pendingExtReleases)
	return tmpl, nil
}

// Clone instantiates an isolated Lua 5.5.1 State from tmpl via zero-relocation Arena copy,
// enforcing memLimit (> 0) across per-State private clone allocations (excluding shared
// frozen Template data) and routing per-State Arena backing blocks through memRes
// (nil uses Go's default heap). Safe to call concurrently.
func (tmpl *Template) Clone(noEnv bool, memLimit int64, memRes MemoryResource) (*State, error) {
	s, err := tmpl.CloneDetached(memLimit, memRes)
	if err != nil {
		return nil, err
	}
	if err := s.InitCloneEnv(noEnv); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// CloneDetached clones tmpl without running the package environment step, so a host can
// bind its owner before InitCloneEnv may call registry metamethods back into Go.
func (tmpl *Template) CloneDetached(memLimit int64, memRes MemoryResource) (*State, error) {
	return tmpl.CloneDetachedWithSeed(memLimit, memRes, 0, false)
}

// CloneDetachedWithSeed clones tmpl like CloneDetached. If tmpl was built with WithSeed,
// clones inherit tmpl's seed by default; passing a conflicting seed via WithSeed is rejected
// so a single State never mixes two string hash seeds across frozen and dynamic strings.
func (tmpl *Template) CloneDetachedWithSeed(memLimit int64, memRes MemoryResource, seed uint32, hasSeed bool) (*State, error) {
	if tmpl == nil {
		return nil, fmt.Errorf("moelua: nil template")
	}
	if hasSeed && (!tmpl.hasSeed || seed != tmpl.strSeed) {
		return nil, fmt.Errorf("moelua: WithSeed cannot override a Template's string hash seed")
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

	var strSeed uint32
	if tmpl.hasSeed {
		strSeed = tmpl.strSeed
	} else {
		strSeed = newStrSeed()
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
		stdRefs:          tmpl.stdRefs,
		typeMetaRefs:     tmpl.typeMetaRefs,
		openedLibs:       tmpl.openedLibs,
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
			seed:        strSeed,
		},
		shapes:     tmpl.shapes,
		twups:      tmpl.twups,
		warnMode:   tmpl.warnMode,
		hasFullPkg: tmpl.hasFullPkg,
		out:        os.Stdout,
		errOut:     os.Stderr,
		startTime:  time.Now(),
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
			case tmplStdFile:
				return s.stdFile(int(x))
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

	// Rebind fresh per-State *luaFile wrappers into the pre-allocated std stream GoRefs slots
	// on setup-free templates (setup templates already rebound all aliases via tmplStdFile above).
	if tmpl.stdRefs[0] != arena.NullRef && tmpl.stdRefs[1] != arena.NullRef && tmpl.stdRefs[2] != arena.NullRef {
		batch := &[3]luaFile{
			{f: os.Stdin, isStd: true},
			{f: os.Stdout, isStd: true},
			{f: os.Stderr, isStd: true},
		}
		for i, ref := range tmpl.stdRefs {
			lf := &batch[i]
			s.stdFiles[i] = lf
			goRefs.Set(arena.AsSmall[Userdata](a, ref).dataRef, lf)
		}
	} else {
		for i, ref := range tmpl.stdRefs {
			if ref != arena.NullRef {
				goRefs.Set(arena.AsSmall[Userdata](a, ref).dataRef, s.stdFile(i))
			}
		}
	}
	s.mem.SetReady(true)

	return s, nil
}

// InitCloneEnv finishes a cloned State: it applies LUA_PATH/LUA_CPATH to an OS-enabled
// package library, or marks the registry LUA_NOENV when noEnv is set. The caller closes
// s on error.
func (s *State) InitCloneEnv(noEnv bool) error {
	var err error
	if noEnv {
		err = s.SetNoEnv()
	} else {
		err = s.applyPackageEnvHost()
	}
	if err != nil && isMemError(err) {
		return newOutOfMemoryError()
	}
	return err
}

// SetNoEnv marks this State to ignore LUA_PATH/LUA_CPATH environment variables (LUA_NOENV).
func (s *State) SetNoEnv() error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	reg := s.registry()
	if reg == nil {
		return fmt.Errorf("moelua: registry unavailable")
	}
	if !reg.hasMeta() {
		if key, ok := s.LookupString("LUA_NOENV"); ok && !reg.RawGetStr(s, key).IsFalsy() {
			return nil
		}
		return s.rawSetStrVal(reg, "LUA_NOENV", BoolValue(true))
	}
	b := s.enterHostBoundary()
	if err := s.tableSetField(TableValue(reg), "LUA_NOENV", BoolValue(true)); err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

// ApplyPackageEnv applies LUA_PATH_5_5/LUA_PATH and LUA_CPATH_5_5/LUA_CPATH to package
// (when OS package searchers are enabled and LUA_NOENV is unset) and enables environment
// application if LibPackage is subsequently opened during template setup.
func (s *State) ApplyPackageEnv() error {
	if s.IsClosed() {
		return ErrStateClosed
	}
	s.applyEnvInSetup = true
	return s.applyPackageEnvHost()
}

func runExtReleases(items []externalString) {
	for i := range items {
		rel := items[i].release
		data := items[i].data
		items[i].release = nil
		items[i].data = nil
		rel(data)
	}
}

// forEachTemplateValue walks every reachable Value slot across b's root fields and live
// GC objects in snap. If onObj is non-nil it is called once per GC object before its slots
// are visited; returning false aborts traversal immediately.
func forEachTemplateValue(b *State, snap arena.CollectorSnapshot, onObj func(ref arena.ObjRef, kind uint8) bool, visit func(vp *Value)) bool {
	visitSlice := func(vs []Value) {
		for i := range vs {
			visit(&vs[i])
		}
	}
	if le, ok := b.uncaughtErr.(*LuaError); ok {
		visit(&le.Val)
	}
	a := b.arena
	for _, head := range [3]arena.ObjRef{snap.AllGC, snap.FinObj, snap.FixedGC} {
		for ref := head; ref != arena.NullRef; ref = a.Header(ref).Next {
			kind := a.Header(ref).Kind
			if onObj != nil && !onObj(ref, kind) {
				return false
			}
			switch kind {
			case gcKindTable:
				t := arena.AsSmall[Table](a, ref)
				if t.arrKind == arrGeneric && t.arrLen > 0 {
					visitSlice(t.arrValSlice(a))
				}
				visitSlice(t.slotsSlice(a))
				if t.hasHash() {
					h := arena.AsSmall[tableHash](a, t.storageRef)
					nodes := h.nodesSlice(a)
					for i := range nodes {
						if nodes[i].key.IsNil() {
							continue
						}
						visit(&nodes[i].key)
						if !nodes[i].val.IsNil() {
							visit(&nodes[i].val)
						}
					}
				}
			case gcKindShape:
				sh := arena.AsSmall[Shape](a, ref)
				visit(&sh.keyVal)
			case gcKindUpvalue:
				uv := arena.AsSmall[Upvalue](a, ref)
				if uv.ownerRef == arena.NullRef {
					visit(&uv.closed)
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
					visit(&cf.closeErr)
					visit(&cf.nativeFn)
				}
				visit(&th.errObj)
				visit(&th.hook)
				stack := th.stackSlice(a)
				if lim > len(stack) {
					lim = len(stack)
				}
				visitSlice(stack[:lim])
				for uvRef := th.openUpval; uvRef != arena.NullRef; {
					uv := arena.AsSmall[Upvalue](a, uvRef)
					if idx := int(uv.stackIdx); idx >= lim && idx < len(stack) {
						visit(&stack[idx])
					}
					uvRef = uv.openNext()
				}
				if maxTBC := int(th.tbclist); maxTBC >= lim {
					deltas := th.tbcDeltas(a)
					for idx := maxTBC; idx >= lim; idx = prevTBC(deltas, idx) {
						if idx < len(stack) {
							visit(&stack[idx])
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
	return true
}

// detachTemplateExternalStrings materializes every surviving setup-time external string
// into an independent immutable gcKindLongStr in b.intern.bootArena (preserving non-short
// kind and object identity for <=40 B and empty strings), rewrites all Value references in b,
// unlinks and frees the external headers and GoRefs entries, and returns any non-nil release
// callbacks to run once Template construction finishes.
func detachTemplateExternalStrings(b *State, snap arena.CollectorSnapshot, extRefs []arena.ObjRef) ([]externalString, []arena.ObjRef, error) {
	remap := make(map[arena.ObjRef]Value, len(extRefs))
	var newLiveLongs []arena.ObjRef
	a := b.arena
	for _, ref := range extRefs {
		ls := arena.AsSmall[LuaString](a, ref)
		str := b.strOf(ls)
		frozenLS, err := b.intern.internLong(nil, str)
		if err != nil {
			return nil, nil, err
		}
		if len(str) > maxShortStringLen {
			if ls.hdr.Flags&strFlagUnhashed == 0 {
				frozenLS.Hash = ls.Hash
				frozenLS.hdr.Flags &^= strFlagUnhashed
			}
			newLiveLongs = append(newLiveLongs, frozenLS.self)
		}
		remap[ref] = StringValue(frozenLS)
	}

	forEachTemplateValue(b, snap, nil, func(vp *Value) {
		if vp.tag != tagString {
			return
		}
		if nv, ok := remap[vp.Ref()]; ok {
			*vp = nv
		}
	})

	b.collector.UnlinkAllGC(func(ref arena.ObjRef) bool {
		_, ok := remap[ref]
		return ok
	})
	var pending []externalString
	for _, ref := range extRefs {
		if data, rel := b.detachExternalString(arena.AsSmall[LuaString](a, ref)); rel != nil {
			pending = append(pending, externalString{data: data, release: rel})
		}
		a.Free(ref)
	}
	return pending, newLiveLongs, nil
}

// scanTemplateObjects walks live bootstrap GC objects to detect any thread with an active
// Lua or host debug hook, collect live long strings reachable from the template, and
// identify surviving external strings to detach before freezing.
func scanTemplateObjects(b *State, snap arena.CollectorSnapshot) ([]arena.ObjRef, []arena.ObjRef, bool) {
	bootArena := b.intern.bootArena
	a := b.arena
	var seen map[arena.ObjRef]struct{}
	var liveLongs []arena.ObjRef
	var extRefs []arena.ObjRef
	ok := forEachTemplateValue(b, snap, func(ref arena.ObjRef, kind uint8) bool {
		switch kind {
		case gcKindLongStr:
			if a.Header(ref).Flags&strFlagExternal != 0 {
				extRefs = append(extRefs, ref)
			}
		case gcKindThread:
			th := arena.AsSmall[Thread](a, ref)
			if th.hasHook() || th.hasHostCont(a) || th.tbcMetaHead != 0 || th.topScopeID != 0 {
				return false
			}
		}
		return true
	}, func(vp *Value) {
		if vp.tag != tagFrozenString {
			return
		}
		ref := vp.Ref()
		if arena.AsFast[LuaString](bootArena, ref).IsShort() {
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
	})
	if !ok {
		return nil, nil, true
	}
	return liveLongs, extRefs, false
}

func cloneFromStdTemplate(mask LibMask, noEnv bool, memLimit int64, memRes MemoryResource) (*State, error) {
	return getStdTemplate(mask).Clone(noEnv, memLimit, memRes)
}

// NewStateDetachedWithLibs instantiates a State with the selected stdlibs without running
// InitCloneEnv so callers can bind owner/options before applying LUA_PATH/LUA_CPATH.
// When hasSeed is false (the default fast path), it clones the cached stdlib template; when
// hasSeed is true, it bootstraps a fresh seeded template so all frozen and dynamic strings
// share the exact requested hash seed (matching PUC-Rio lua_newstate(f, ud, seed)).
func NewStateDetachedWithLibs(mask LibMask, memLimit int64, memRes MemoryResource, seed uint32, hasSeed bool) (*State, error) {
	if !hasSeed {
		return getStdTemplate(mask).CloneDetached(memLimit, memRes)
	}
	tmpl, err := BuildTemplateWithSeed(mask, 0, nil, seed, true, nil)
	if err != nil {
		return nil, err
	}
	return tmpl.CloneDetachedWithSeed(memLimit, memRes, seed, true)
}

const (
	defaultLuaPath  = "./?.lua;./?/init.lua"
	defaultLuaCPath = "./?.so;/usr/local/lib/lua/5.5/?.so"
)

func lookupPackageEnv(verEnv, baseEnv string) (string, bool) {
	if raw, found := os.LookupEnv(verEnv); found {
		return raw, true
	}
	return os.LookupEnv(baseEnv)
}

// applyPackageEnvHost applies LUA_PATH_5_5 / LUA_PATH and LUA_CPATH_5_5 / LUA_CPATH
// with Lua 5.5 ';;' default-path substitution inside a host boundary when needed.
func (s *State) applyPackageEnvHost() error {
	if !s.hasFullPkg {
		return nil
	}
	rawPath, hasPathEnv := lookupPackageEnv("LUA_PATH_5_5", "LUA_PATH")
	rawCPath, hasCPathEnv := lookupPackageEnv("LUA_CPATH_5_5", "LUA_CPATH")
	if !hasPathEnv && !hasCPathEnv {
		return nil
	}
	pkg := s.activePackageTable()
	if pkg == nil || !pkg.isFullPkg() {
		return nil
	}
	b := s.enterHostBoundary()
	if err := s.applyPackageEnvValues(pkg, true, rawPath, hasPathEnv, rawCPath, hasCPathEnv); err != nil {
		return b.fail(s, err)
	}
	b.restore()
	return nil
}

type preparedPackageEnv struct {
	pathKey, pathVal   *LuaString
	cpathKey, cpathVal *LuaString
}

// preparePackageEnv checks LUA_NOENV and interns expanded LUA_PATH/LUA_CPATH strings,
// pinning every interned key/value in caller's PinTemp scope.
func (s *State) preparePackageEnv(rawPath string, hasPathEnv bool, rawCPath string, hasCPathEnv bool) (preparedPackageEnv, error) {
	var out preparedPackageEnv
	prepareField := func(field, raw string, found bool, dflt string) (key, val *LuaString, err error) {
		if !found {
			return nil, nil, nil
		}
		// Match loadlib.c:278 -> lapi.c:603: lua_pushfstring runs luaC_checkGC before noenv(L).
		if err = s.GCCheckHostVal(NilValue()); err != nil {
			return nil, nil, err
		}
		noEnv, nerr := s.checkNoEnv()
		if nerr != nil {
			return nil, nil, nerr
		}
		if noEnv {
			// Match loadlib.c:282-283 -> lapi.c:564: lua_pushexternalstring(dft) runs luaC_checkGC.
			return nil, nil, s.GCCheckHostVal(NilValue())
		}
		val, err = s.internExpandedPath(raw, dflt)
		if err != nil {
			return nil, nil, err
		}
		if err = s.PinTemp(StringValue(val)); err != nil {
			return nil, nil, err
		}
		// Match loadlib.c:285/299 -> lapi.c:581/549: pushing the expanded path runs luaC_checkGC.
		if err = s.GCCheckHostVal(StringValue(val)); err != nil {
			return nil, nil, err
		}
		key, err = s.InternKey(field)
		if err != nil {
			return nil, nil, err
		}
		if err = s.PinTemp(StringValue(key)); err != nil {
			return nil, nil, err
		}
		return key, val, nil
	}
	var err error
	if out.pathKey, out.pathVal, err = prepareField("path", rawPath, hasPathEnv, defaultLuaPath); err != nil {
		return out, err
	}
	if out.cpathKey, out.cpathVal, err = prepareField("cpath", rawCPath, hasCPathEnv, defaultLuaCPath); err != nil {
		return out, err
	}
	return out, nil
}

func (s *State) applyPackageEnvValues(pkg *Table, pinPkg bool, rawPath string, hasPathEnv bool, rawCPath string, hasCPathEnv bool) error {
	mark := s.PinTempMark()
	defer s.UnpinTemp(mark)
	if pinPkg {
		if err := s.PinTemp(TableValue(pkg)); err != nil {
			return err
		}
	}

	env, err := s.preparePackageEnv(rawPath, hasPathEnv, rawCPath, hasCPathEnv)
	if err != nil {
		return err
	}

	prevPath := NilValue()
	if env.pathKey != nil {
		prevPath = pkg.RawGetStr(s, env.pathKey)
		if !prevPath.IsNil() {
			if err := s.PinTemp(prevPath); err != nil {
				return err
			}
		}
		if err := pkg.RawSetStr(s, env.pathKey, StringValue(env.pathVal)); err != nil {
			return err
		}
	}
	if env.cpathKey != nil {
		if err := pkg.RawSetStr(s, env.cpathKey, StringValue(env.cpathVal)); err != nil {
			if env.pathKey != nil {
				// Best-effort rollback: ignore secondary rollback errors so the primary cpath error is preserved.
				_ = pkg.RawSetStr(s, env.pathKey, prevPath)
			}
			return err
		}
	}
	return nil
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
