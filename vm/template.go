package vm

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

type tmplSrcCharge struct {
	bytes int64
	ext   bool
}

type tmplProtoDesc struct {
	proto        *bytecode.Proto
	arenaRef     arena.ObjRef
	protoIdx     uint32
	goBytes      int64
	extGoBytes   int64
	srcChargeIdx int
}

// Template is an immutable, compacted Arena snapshot of a configured Lua 5.5.1 environment.
// Multiple goroutines may call (*Template).Clone / CloneInto concurrently to spawn fully
// isolated States in microseconds without re-running library registration.
type Template struct {
	// Immutable read-only frozen bootstrap strings shared across cloned States via 1 pointer.
	shared    *tmplShared
	nextStrID uint64

	// Read-only Arena & GoRefs snapshots cloned per State.
	arena            *arena.Arena
	goRefs           *arena.GoRefs
	hasMutableGoRefs bool
	gcSnap           arena.CollectorSnapshot

	// Snapshot metadata copied into each cloned State (all ObjRefs remain identical!).
	mainThreadRef  arena.ObjRef
	registryRef    arena.ObjRef
	stringMetaRef  arena.ObjRef
	fileMetaRef    arena.ObjRef
	pkgRef         arena.ObjRef
	stdinRef       arena.ObjRef
	stdoutRef      arena.ObjRef
	stderrRef      arena.ObjRef
	typeMetaRefs   [9]arena.ObjRef
	openedLibs     LibMask
	pkgAllowOS     bool
	fsSearchers    int
	protoEpoch     uint64
	nextUpvalToken uint64
	defaultSeed    uint32
	extraMemBytes  int64

	protos          []*tmplProtoDesc
	protoSrcCharges []tmplSrcCharge
	freeProtoIDs    []uint32

	nextShapeID     uint64
	shapesRootRef   arena.ObjRef
	metaRoots       map[metaRootKey]arena.ObjRef
	metaTrans       map[metaTransKey]arena.ObjRef
	transShapes     []arena.ObjRef
	proxyShapes     []arena.ObjRef
	hashedTables    []arena.ObjRef
	twups           []arena.ObjRef
	hasDeadHashKeys bool
	warnOn          bool
	noEnv           bool
	pkgEnvBaked     bool
	immUpvalTokens  map[uint32][]uint64
	extStrs         []extStrEntry
	extStrFree      []uint32
}

var (
	stdTmplAllOnce sync.Once
	stdTmplAll     *Template

	stdTmplCache atomic.Pointer[map[LibMask]*Template]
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
	if cur := stdTmplCache.Load(); cur != nil {
		if t, ok := (*cur)[mask]; ok {
			return t
		}
	}

	t, err := BuildTemplate(mask, nil)
	if err != nil {
		panic(err)
	}
	for {
		cur := stdTmplCache.Load()
		var n int
		if cur != nil {
			if existing, ok := (*cur)[mask]; ok {
				return existing
			}
			n = len(*cur)
		}
		if n >= maxCachedLibTemplates {
			return t
		}
		next := make(map[LibMask]*Template, n+1)
		if cur != nil {
			maps.Copy(next, *cur)
		}
		next[mask] = t
		if stdTmplCache.CompareAndSwap(cur, &next) {
			return t
		}
	}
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
		if b.abortErr != nil {
			err := b.abortErr
			b.Close()
			return nil, err
		}
		if err := b.ConsumeMemErr(); err != nil {
			b.Close()
			return nil, err
		}
		b.compactOpenFiles()
		if n := b.openFileCount(); n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d open file handle(s); close files before finalizing template", n)
		}
		if n := b.pinnedCount() + b.tempRootsLen; n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d pinned Handle(s); release pins before finalizing template", n)
		}
		if th := b.cur(); th != nil && (th.nframe != 0 || th.hookMask != 0 || th.hostHookRef != arena.NullGoHandle) {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left active call frames or debug hooks")
		}
		// Clear transient setup controls and normalize GC to incremental mode before collecting
		// temporary setup garbage so CollectorSnapshot starts cleanly in GCSPause.
		b.SetContext(nil)
		b.SetInstructionLimit(0)
		b.SetMemoryLimit(0)
		b.SetAllocHook(nil)
		b.closeJIT()
		b.collector.SetMode(arena.ModeIncremental)
		b.CollectFull()
		b.compactOpenFiles()
		if n := b.openFileCount(); n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d open file handle(s) after GC", n)
		}
		if n := b.pinnedCount() + b.tempRootsLen; n > 0 {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left %d pinned Handle(s) after GC", n)
		}
		if th := b.cur(); th != nil && (th.nframe != 0 || th.hookMask != 0 || th.hostHookRef != arena.NullGoHandle) {
			b.Close()
			return nil, fmt.Errorf("moelua: template setup left active call frames or debug hooks after GC")
		}
	}

	// Clear template GoRefs handles on std file Userdatas so each cloned State binds fresh
	// os.Stdin/os.Stdout/os.Stderr handles without retaining template-owned *luaFile wrappers.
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
		if lf.r != nil {
			b.subExtraMem(int64(lf.r.Size()))
		}
		b.goRefs.Free(u.dataRef)
		u.dataRef = arena.NullGoHandle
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
				if x.r != nil {
					b.subExtraMem(int64(x.r.Size()))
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
	var protoSrcCharges []tmplSrcCharge
	if len(b.protos) > 1 {
		protos = make([]*tmplProtoDesc, len(b.protos))
		var srcChargeMap map[*protoSharedCharge]int
		for i := 1; i < len(b.protos); i++ {
			if bp := b.protos[i]; bp != nil {
				// Free any template-time polymorphic IC slots owned by off-Arena (mode "B")
				// inline caches before Arena compaction so cloned Arenas stay clean.
				if ap := arena.AsSmall[ArenaProto](b.arena, bp.arenaRef); ap.icRef == arena.NullRef {
					for j := range bp.ic {
						if bp.ic[j].polyRef != arena.NullRef {
							b.arena.Free(bp.ic[j].polyRef)
							bp.ic[j].polyRef = arena.NullRef
						}
					}
				}
				scIdx := -1
				if bp.srcCharge != nil {
					if srcChargeMap == nil {
						srcChargeMap = make(map[*protoSharedCharge]int)
					}
					var ok bool
					if scIdx, ok = srcChargeMap[bp.srcCharge]; !ok {
						scIdx = len(protoSrcCharges)
						srcChargeMap[bp.srcCharge] = scIdx
						protoSrcCharges = append(protoSrcCharges, tmplSrcCharge{
							bytes: bp.srcCharge.bytes,
							ext:   bp.srcCharge.ext,
						})
					}
				}
				protos[i] = &tmplProtoDesc{
					proto:        bp.proto,
					arenaRef:     bp.arenaRef,
					protoIdx:     bp.protoIdx,
					goBytes:      bp.goBytes,
					extGoBytes:   bp.extGoBytes,
					srcChargeIdx: scIdx,
				}
			}
		}
	}

	// Materialize any surviving external strings created during setup into immutable
	// Go strings with release == nil (releasing setup-owned buffers once) so cloned
	// States never share mutable buffers or double-call release callbacks. Trim trailing
	// empty slots and preserve interior holes in extStrFree so clones avoid unnecessary
	// State.ext allocations and reuse interior slots cleanly.
	var tmplExtStrs []extStrEntry
	var tmplExtStrFree []uint32
	if b.ext != nil && len(b.ext.extStrs) > 1 {
		free := make([]bool, len(b.ext.extStrs))
		for _, slot := range b.ext.extStrFree {
			if int(slot) > 0 && int(slot) < len(free) {
				free[slot] = true
			}
		}
		lastLive := 0
		for i := len(b.ext.extStrs) - 1; i >= 1; i-- {
			if !free[i] {
				lastLive = i
				break
			}
		}
		if lastLive > 0 {
			tmplExtStrs = make([]extStrEntry, lastLive+1)
			for i := 1; i <= lastLive; i++ {
				if free[i] {
					tmplExtStrFree = append(tmplExtStrFree, uint32(i))
					continue
				}
				e := b.ext.extStrs[i]
				tmplExtStrs[i] = extStrEntry{str: strings.Clone(e.str)}
				if e.charged > 0 {
					b.subExtStrBytes(e.charged)
				}
				if e.release != nil {
					e.release()
				}
				b.ext.extStrs[i] = extStrEntry{}
			}
		}
	}

	// Freeze all bootstrap strings into the template's read-only string arena and compact
	// both snapshot arenas so Clone() copies one flat slab with zero pointer relocation.
	shared := b.intern.FreezeBootstrap()
	b.arena.CompactSnapshot()
	b.closeJIT()

	var immTokens map[uint32][]uint64
	if b.ext != nil {
		immTokens = cloneUpvalTokens(b.ext.immUpvalTokens)
	}
	var metaRoots map[metaRootKey]arena.ObjRef
	if len(b.shapes.metaRoots) > 0 {
		metaRoots = maps.Clone(b.shapes.metaRoots)
	}
	var metaTrans map[metaTransKey]arena.ObjRef
	if len(b.shapes.metaTrans) > 0 {
		metaTrans = maps.Clone(b.shapes.metaTrans)
	}

	return &Template{
		shared:           shared,
		nextStrID:        b.intern.nextID,
		arena:            b.arena,
		goRefs:           tmplGoRefs,
		hasMutableGoRefs: hasMutableGoRefs,
		gcSnap:           b.collector.Snapshot(),
		mainThreadRef:    b.mainThreadRef,
		registryRef:      b.registryRef,
		stringMetaRef:    b.stringMetaRef,
		fileMetaRef:      b.fileMetaRef,
		pkgRef:           b.pkgRef,
		stdinRef:         stdinRef,
		stdoutRef:        stdoutRef,
		stderrRef:        stderrRef,
		typeMetaRefs:     b.typeMetaRefs,
		openedLibs:       b.openedLibs,
		pkgAllowOS:       b.pkgAllowOS,
		fsSearchers:      b.fsSearchers,
		protoEpoch:       b.protoEpoch,
		nextUpvalToken:   b.nextUpvalToken,
		defaultSeed:      b.intern.seed,
		extraMemBytes:    b.extraMemBytes,
		protos:           protos,
		protoSrcCharges:  protoSrcCharges,
		freeProtoIDs:     slices.Clone(b.freeProtoIDs),
		nextShapeID:      b.shapes.nextID,
		shapesRootRef:    b.shapes.rootRef,
		metaRoots:        metaRoots,
		metaTrans:        metaTrans,
		transShapes:      slices.Clone(b.shapes.transShapes),
		proxyShapes:      slices.Clone(b.shapes.proxyShapes),
		hashedTables:     slices.Clone(b.hashedTables),
		twups:            slices.Clone(b.twups),
		hasDeadHashKeys:  b.hasDeadHashKeys,
		warnOn:           b.warnOn,
		noEnv:            b.noEnv,
		pkgEnvBaked:      b.applyEnvInSetup,
		immUpvalTokens:   immTokens,
		extStrs:          tmplExtStrs,
		extStrFree:       tmplExtStrFree,
	}, nil
}

// Clone instantiates an isolated Lua 5.5.1 State from tmpl via zero-relocation Arena copy.
// Safe to call concurrently from multiple goroutines.
func (tmpl *Template) Clone(noEnv bool) *State {
	s := &State{}
	tmpl.CloneInto(s, noEnv)
	return s
}

// CloneInto initializes dst in place as an isolated Lua 5.5.1 State cloned from tmpl
// (zero extra State/Collector/GoRefs heap allocations when embedded in a host wrapper).
// Safe to call concurrently from multiple goroutines.
func (tmpl *Template) CloneInto(s *State, noEnv bool) {
	a := tmpl.arena.CloneSnapshot()

	var protos []*boundProto
	var extProtoBytes int64
	if len(tmpl.protos) > 1 {
		protos = make([]*boundProto, len(tmpl.protos))
		var srcCharges []*protoSharedCharge
		if len(tmpl.protoSrcCharges) > 0 {
			srcCharges = make([]*protoSharedCharge, len(tmpl.protoSrcCharges))
			for i, sc := range tmpl.protoSrcCharges {
				srcCharges[i] = &protoSharedCharge{bytes: sc.bytes, ext: sc.ext}
				if sc.ext {
					extProtoBytes += sc.bytes
				}
			}
		}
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
				for j := range ic {
					if ic[j].polyRef != arena.NullRef {
						a.Free(ic[j].polyRef)
					}
				}
				clear(ic)
			} else if OptimizeEnabled && tp.proto.ICCount > 0 {
				// Recreate fresh off-Arena inline cache for fixed-buffer ("B") protos cloned from template.
				ic = make([]ICEntry, tp.proto.ICCount)
			}
			var sub []arena.ObjRef
			if ap.subRef != arena.NullRef && ap.nSub > 0 {
				sub = arena.SliceFast[arena.ObjRef](a, ap.subRef, 0, int(ap.nSub))
			}
			var sc *protoSharedCharge
			if tp.srcChargeIdx >= 0 {
				sc = srcCharges[tp.srcChargeIdx]
				sc.refs++
			}
			extProtoBytes += tp.extGoBytes
			protos[i] = &boundProto{
				proto:      tp.proto,
				insns:      codeOf(tp.proto.Code),
				consts:     consts,
				icSlots:    tp.proto.ICSlot,
				ic:         ic,
				sub:        sub,
				arenaRef:   tp.arenaRef,
				protoIdx:   tp.protoIdx,
				goBytes:    tp.goBytes,
				extGoBytes: tp.extGoBytes,
				numParams:  tp.proto.NumParams,
				maxStack:   tp.proto.MaxStackSize,
				isVararg:   tp.proto.IsVararg(),
				srcCharge:  sc,
			}
		}
	}

	seed := tmpl.defaultSeed
	if seed == 0 {
		seed = globalStrSeed
	}
	*s = State{
		arena:           a,
		mainThreadRef:   tmpl.mainThreadRef,
		curRef:          tmpl.mainThreadRef,
		registryRef:     tmpl.registryRef,
		stringMetaRef:   tmpl.stringMetaRef,
		fileMetaRef:     tmpl.fileMetaRef,
		pkgRef:          tmpl.pkgRef,
		stdinRef:        tmpl.stdinRef,
		stdoutRef:       tmpl.stdoutRef,
		stderrRef:       tmpl.stderrRef,
		typeMetaRefs:    tmpl.typeMetaRefs,
		openedLibs:      tmpl.openedLibs,
		pkgAllowOS:      tmpl.pkgAllowOS,
		fsSearchers:     tmpl.fsSearchers,
		protoEpoch:      tmpl.protoEpoch,
		nextUpvalToken:  tmpl.nextUpvalToken,
		protos:          protos,
		freeProtoIDs:    slices.Clone(tmpl.freeProtoIDs),
		extraMemBytes:   tmpl.extraMemBytes,
		extStrBytes:     extProtoBytes,
		intern: stringInterner{
			shared: tmpl.shared,
			seed:   seed,
			nextID: tmpl.nextStrID,
		},
		shapes: shapeRegistry{
			nextID:          tmpl.nextShapeID,
			rootRef:         tmpl.shapesRootRef,
			metaRoots:       tmpl.metaRoots,
			metaRootsShared: tmpl.metaRoots != nil,
			metaTrans:       tmpl.metaTrans,
			metaTransShared: tmpl.metaTrans != nil,
			transShapes:     slices.Clone(tmpl.transShapes),
			proxyShapes:     slices.Clone(tmpl.proxyShapes),
		},
		hashedTables:    slices.Clone(tmpl.hashedTables),
		twups:           slices.Clone(tmpl.twups),
		hasDeadHashKeys: tmpl.hasDeadHashKeys,
		warnOn:          tmpl.warnOn,
		startTime:       time.Now(),
	}
	if len(tmpl.immUpvalTokens) > 0 {
		s.ensureExt().immUpvalTokens = cloneUpvalTokens(tmpl.immUpvalTokens)
	}
	if len(tmpl.extStrs) > 0 {
		ext := s.ensureExt()
		ext.extStrs = slices.Clone(tmpl.extStrs)
		if len(tmpl.extStrFree) > 0 {
			ext.extStrFree = slices.Clone(tmpl.extStrFree)
		}
	}
	if tmpl.hasMutableGoRefs {
		tmpl.goRefs.CloneInto(&s.goRefsVal, func(v any) any {
			switch x := v.(type) {
			case *gmatchState:
				if x == nil {
					return nil
				}
				return &gmatchState{
					it:     x.it.CloneWithCancel(s.dynamicNativeCancelFunc()),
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
		tmpl.goRefs.CloneInto(&s.goRefsVal, nil)
	}
	s.goRefs = &s.goRefsVal

	s.initCollector()
	s.collector.RestoreSnapshot(tmpl.gcSnap)
	s.seedRNG(makeRandomSeed(s), 0)

	// Bind fresh GoRefs handles for stdin, stdout, stderr when LibIO is present in tmpl,
	// and preserve whichever default input/output streams setup configured (e.g. io.output(io.stderr)).
	if tmpl.stdinRef != arena.NullRef {
		u := arena.AsSmall[Userdata](a, tmpl.stdinRef)
		u.dataRef = s.goRefs.Alloc(&luaFile{f: os.Stdin, isStd: true})
		u.hdr.Flags |= udFlagFile
		s.stdinInput = userdataRefValue(tmpl.stdinRef)
	}
	if tmpl.stdoutRef != arena.NullRef {
		u := arena.AsSmall[Userdata](a, tmpl.stdoutRef)
		u.dataRef = s.goRefs.Alloc(&luaFile{f: os.Stdout, isStd: true})
		u.hdr.Flags |= udFlagFile
	}
	if tmpl.stderrRef != arena.NullRef {
		u := arena.AsSmall[Userdata](a, tmpl.stderrRef)
		u.dataRef = s.goRefs.Alloc(&luaFile{f: os.Stderr, isStd: true})
		u.hdr.Flags |= udFlagFile
	}
	s.noEnv = tmpl.noEnv || noEnv

	if !s.noEnv && !tmpl.pkgEnvBaked && !s.isNoEnv() {
		s.applyPackageEnv()
	}
}

// SetNoEnv marks this State to ignore LUA_PATH/LUA_CPATH environment variables (LUA_NOENV).
func (s *State) SetNoEnv() {
	s.noEnv = true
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
	defaultLuaPath  = "/usr/local/share/lua/5.5/?.lua;/usr/local/share/lua/5.5/?/init.lua;/usr/local/lib/lua/5.5/?.lua;/usr/local/lib/lua/5.5/?/init.lua;./?.lua;./?/init.lua"
	defaultLuaCPath = "/usr/local/lib/lua/5.5/?.so;/usr/local/lib/lua/5.5/loadall.so;./?.so"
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
		pkg.RawSetStr(s, s.intern.Intern("path"), StringValue(s.intern.Intern(expandDefaultPath(v, defaultLuaPath))))
	} else if v, ok := os.LookupEnv("LUA_PATH"); ok {
		pkg.RawSetStr(s, s.intern.Intern("path"), StringValue(s.intern.Intern(expandDefaultPath(v, defaultLuaPath))))
	}
	if v, ok := os.LookupEnv("LUA_CPATH_5_5"); ok {
		pkg.RawSetStr(s, s.intern.Intern("cpath"), StringValue(s.intern.Intern(expandDefaultPath(v, defaultLuaCPath))))
	} else if v, ok := os.LookupEnv("LUA_CPATH"); ok {
		pkg.RawSetStr(s, s.intern.Intern("cpath"), StringValue(s.intern.Intern(expandDefaultPath(v, defaultLuaCPath))))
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
