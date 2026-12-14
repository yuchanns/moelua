package vm

import (
	"hash/maphash"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

const maxShortStringLen = 40

const (
	strFlagFixed uint8 = 1 << 0 // frozen template string (never swept)
)

// globalStrSeed is initialized once per process from crypto/random maphash.MakeSeed()
// so both short and lazy long strings resist HashDoS while remaining cross-State shareable.
var globalStrSeed = initGlobalStrSeed()

func initGlobalStrSeed() uint32 {
	var h maphash.Hash
	h.SetSeed(maphash.MakeSeed())
	h.WriteString("moelua55")
	s := uint32(h.Sum64())
	if s == 0 {
		s = 0x9e3779b9
	}
	return s
}

// LuaString is a noscan Lua 5.5 string stored contiguously inside an Arena slab page
// or dedicated large span: 40-byte header followed immediately by Len inline payload bytes.
// ptrdata(LuaString) == 0 so Go's GC never scans Lua strings.
// Short strings (Len <= 40) are interned per State via intrusive HNext chains so ObjRef
// equality == string equality and hash/ID lookups never touch string bytes.
type LuaString struct {
	hdr   arena.GCHeader // 8B: Next (allgc list), Kind (short/long), Mark, Class, Flags
	ID    uint64         // 8B: monotonically unique per-State short-string ID (0 for long strings)
	Len   uint64         // 8B: exact byte length (64-bit, aligned with Lua 5.5 size_t)
	Hash  uint32         // 4B: FNV-1a hash (eager for short strings, lazy for long strings)
	HNext arena.ObjRef   // 4B: intrusive hash bucket chain in stringInterner.buckets (short only)
	self  arena.ObjRef   // 4B: own ObjRef inside frozenArena (if strFlagFixed) or State.arena
	_     uint32         // 4B pad -> 40B exact (8-byte aligned payload)
}

const (
	luaStringHeaderSize = int(unsafe.Sizeof(LuaString{}))
	maxLuaStringLen     = arena.MaxAllocSize - luaStringHeaderSize
)

const (
	_ = uint(40 - unsafe.Sizeof(LuaString{}))
	_ = uint(unsafe.Sizeof(LuaString{}) - 40)
)

// Str returns a zero-copy string view of ls's inline Arena payload bytes.
// Valid while ls remains live in its owning State's Arena; host callers retaining
// a Go string beyond Lua GC or State.Close must copy via strings.Clone.
func (ls *LuaString) Str() string {
	if ls == nil || ls.Len == 0 {
		return ""
	}
	return unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(ls), luaStringHeaderSize)), ls.Len)
}

// IsShort reports whether ls is an interned short string (Len <= 40).
func (ls *LuaString) IsShort() bool {
	return ls != nil && ls.hdr.Kind == gcKindShortStr
}

// IsFixed reports whether ls belongs to the immutable process-wide frozen stdlib arena.
func (ls *LuaString) IsFixed() bool {
	return ls != nil && ls.hdr.Flags&strFlagFixed != 0
}

// newTransientLongString wraps str in a standalone noscan byte buffer for non-mutating
// read-only table lookups (State.LookupString) without touching State.arena.
func newTransientLongString(str string) *LuaString {
	buf := make([]byte, luaStringHeaderSize+len(str))
	ls := (*LuaString)(unsafe.Pointer(unsafe.SliceData(buf)))
	ls.hdr.Kind = gcKindLongStr
	ls.hdr.Flags = strFlagFixed
	ls.Len = uint64(len(str))
	copy(buf[luaStringHeaderSize:], str)
	return ls
}

// Metamethod tag indices matching PUC-Rio Lua 5.5.1 ltm.h.
type TM uint8

const (
	TMIndex TM = iota
	TMNewIndex
	TMGC
	TMMode
	TMLen
	TMEq
	TMAdd
	TMSub
	TMMul
	TMMod
	TMPow
	TMDiv
	TMIDiv
	TMBand
	TMBor
	TMBxor
	TMShl
	TMShr
	TMUnm
	TMBnot
	TMLt
	TMLe
	TMConcat
	TMCall
	TMClose
	TMToString
	TMPairs
	tmCount
)

var tmNames = [tmCount]string{
	TMIndex:    "__index",
	TMNewIndex: "__newindex",
	TMGC:       "__gc",
	TMMode:     "__mode",
	TMLen:      "__len",
	TMEq:       "__eq",
	TMAdd:      "__add",
	TMSub:      "__sub",
	TMMul:      "__mul",
	TMMod:      "__mod",
	TMPow:      "__pow",
	TMDiv:      "__div",
	TMIDiv:     "__idiv",
	TMBand:     "__band",
	TMBor:      "__bor",
	TMBxor:     "__bxor",
	TMShl:      "__shl",
	TMShr:      "__shr",
	TMUnm:      "__unm",
	TMBnot:     "__bnot",
	TMLt:       "__lt",
	TMLe:       "__le",
	TMConcat:   "__concat",
	TMCall:     "__call",
	TMClose:    "__close",
	TMToString: "__tostring",
	TMPairs:    "__pairs",
}

func (s *State) joinStrings(parts ...string) (string, error) {
	var total int64
	for _, p := range parts {
		total += int64(len(p))
	}
	if s.memLimit > 0 {
		if err := s.checkMem(total + 48); err != nil {
			return "", err
		}
	}
	var sb strings.Builder
	sb.Grow(int(total))
	for _, p := range parts {
		sb.WriteString(p)
	}
	return sb.String(), nil
}

// hashString computes a fast 32-bit FNV-1a hash seeded with state seed.
func hashString(s string, seed uint32) uint32 {
	h := uint32(2166136261) ^ seed
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	if h == 0 {
		h = 1
	}
	return h
}

const (
	minStrBuckets = 32
)

type stringInterner struct {
	// Immutable process-wide frozen stdlib short strings (shared read-only across States).
	frozenArena   *arena.Arena
	frozenBuckets []arena.ObjRef
	tms           *[tmCount]*LuaString

	// Per-State unified noscan Arena + Collector and PUC-Rio lstring.c short-string hash table.
	// During bootstrap (bootstrapping == true), strings are allocated into bootstrapArena and
	// frozen into stdTemplate.strArena so cloned States share all stdlib strings read-only.
	arena     *arena.Arena
	collector *arena.Collector
	ledger    *arena.Ledger
	bootArena *arena.Arena
	buckets   []arena.ObjRef // noscan []uint32; power-of-2 length

	nextID        uint64
	seed          uint32
	frozenMask    uint32
	bootAll       arena.ObjRef
	nuse          int32 // count of live dynamic short strings in buckets
	bootstrapping bool
}

var fixedErrMsgs = [...]string{
	"not enough memory",
	"C stack overflow",
	"<no error object>",
	"error in error handling",
	"interrupted!",
	"variable '?' got a non-closable value",
}

func newBootstrapStringInterner() stringInterner {
	boot := arena.New()
	si := stringInterner{
		seed:          globalStrSeed,
		nextID:        1,
		frozenArena:   boot,
		bootstrapping: true,
		bootArena:     boot,
		tms:           new([tmCount]*LuaString),
	}
	for i := range tmCount {
		ls, err := si.Intern(tmNames[i])
		if err != nil {
			panic(err)
		}
		si.tms[i] = ls
	}
	for _, msg := range fixedErrMsgs {
		if _, err := si.Intern(msg); err != nil {
			panic(err)
		}
	}
	return si
}

func (si *stringInterner) activeArena() *arena.Arena {
	if si.bootstrapping {
		return si.bootArena
	}
	return si.arena
}

func (si *stringInterner) resizeBuckets(newSize int) {
	si.resizeBucketsInTx(nil, newSize)
}

func (si *stringInterner) resizeBucketsInTx(tx *arena.ReserveTx, newSize int) bool {
	if newSize < minStrBuckets {
		newSize = minStrBuckets
	}
	oldBytes := si.bucketBytes()
	newBytes := int64(newSize) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	delta := newBytes - oldBytes
	if si.ledger != nil && delta != 0 {
		if tx != nil && tx.Active() && delta > 0 {
			if !si.ledger.CommitTxDelta(tx, 0, delta, true) {
				return false
			}
		} else {
			si.ledger.AdjustMetadata(delta)
		}
	}
	nb := make([]arena.ObjRef, newSize)
	mask := uint32(newSize - 1)
	a := si.activeArena()
	for _, head := range si.buckets {
		for ref := head; ref != arena.NullRef; {
			ls := arena.AsSmall[LuaString](a, ref)
			next := ls.HNext
			idx := ls.Hash & mask
			ls.HNext = nb[idx]
			nb[idx] = ref
			ref = next
		}
	}
	si.buckets = nb
	return true
}

// FreezeBootstrap marks all strings allocated during bootstrap as immutable fixed
// stdlib strings and returns the read-only frozen arena + bucket table for stdTemplate.
func (si *stringInterner) FreezeBootstrap() (*arena.Arena, []arena.ObjRef, uint32) {
	if si.bootArena == nil {
		return nil, nil, 0
	}
	for ref := si.bootAll; ref != arena.NullRef; {
		ls := arena.AsFast[LuaString](si.bootArena, ref)
		ls.hash()
		ls.hdr.Flags |= strFlagFixed
		ref = ls.hdr.Next
	}
	if len(si.buckets) == 0 {
		si.buckets = make([]arena.ObjRef, minStrBuckets)
	}
	want := minStrBuckets
	for want < int(si.nuse)*2 {
		want <<= 1
	}
	if want > len(si.buckets) {
		si.resizeBuckets(want)
	}
	si.bootArena.UnbindLedger()
	return si.bootArena, si.buckets, uint32(len(si.buckets) - 1)
}

func (si *stringInterner) unlinkBucket(target arena.ObjRef, hash uint32) {
	if len(si.buckets) == 0 || si.arena == nil {
		return
	}
	idx := hash & uint32(len(si.buckets)-1)
	a := si.arena
	var prev arena.ObjRef
	for cur := si.buckets[idx]; cur != arena.NullRef; {
		ls := arena.AsSmall[LuaString](a, cur)
		if cur == target {
			if prev == arena.NullRef {
				si.buckets[idx] = ls.HNext
			} else {
				arena.AsSmall[LuaString](a, prev).HNext = ls.HNext
			}
			ls.HNext = arena.NullRef
			si.nuse--
			return
		}
		prev = cur
		cur = ls.HNext
	}
}

// checkSizes shrinks the dynamic short-string hash table when sparsely populated
// (matching PUC-Rio lgc.c:checkSizes).
func (si *stringInterner) checkSizes() {
	if len(si.buckets) > minStrBuckets && int(si.nuse) < len(si.buckets)/4 {
		si.resizeBuckets(len(si.buckets) / 2)
	}
}

func (si *stringInterner) bucketBytes() int64 {
	return int64(len(si.buckets)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
}

func (si *stringInterner) nextBucketGrowDelta() int64 {
	if len(si.buckets) == 0 {
		return int64(minStrBuckets) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	}
	if int(si.nuse) >= len(si.buckets) {
		return int64(len(si.buckets)) * int64(unsafe.Sizeof(arena.ObjRef(0)))
	}
	return 0
}

// LiveDynamicShort returns the number of live dynamic short strings in this State.
func (si *stringInterner) LiveDynamicShort() int {
	return int(si.nuse)
}

// Close releases per-State dynamic string table metadata (State.Close frees the Arena).
func (si *stringInterner) Close() {
	if !si.bootstrapping && si.ledger != nil {
		if b := si.bucketBytes(); b > 0 {
			si.ledger.AdjustMetadata(-b)
		}
	}
	si.buckets = nil
	si.nuse = 0
	si.arena = nil
	si.collector = nil
	si.ledger = nil
}

// hash computes State-private hashes lazily. Frozen strings are prehashed before sharing.
func (ls *LuaString) hash() uint32 {
	if ls.Hash == 0 {
		ls.Hash = hashString(ls.Str(), globalStrSeed)
	}
	return ls.Hash
}

// lookupExistingShort returns an already-interned short *LuaString if present
// without allocating or mutating GC headers.
func (si *stringInterner) lookupExistingShort(s string) (*LuaString, bool) {
	if len(s) > maxShortStringLen {
		return nil, false
	}
	return si.lookupShortHashed(s, hashString(s, si.seed), false)
}

func (si *stringInterner) lookupShortHashed(s string, h uint32, resurrect bool) (*LuaString, bool) {
	if len(si.frozenBuckets) > 0 {
		for ref := si.frozenBuckets[h&si.frozenMask]; ref != arena.NullRef; {
			ls := arena.AsSmall[LuaString](si.frozenArena, ref)
			if ls.Hash == h && ls.Len == uint64(len(s)) && ls.Str() == s {
				return ls, true
			}
			ref = ls.HNext
		}
	}
	a := si.activeArena()
	if len(si.buckets) > 0 && a != nil {
		mask := uint32(len(si.buckets) - 1)
		for ref := si.buckets[h&mask]; ref != arena.NullRef; {
			ls := arena.AsSmall[LuaString](a, ref)
			if ls.Hash == h && ls.Len == uint64(len(s)) && ls.Str() == s {
				if resurrect && !si.bootstrapping && si.collector != nil && ls.hdr.IsDead(si.collector.OtherWhite()) {
					// Resurrect dead-but-unswept short string during incremental sweep (lstring.c:internshrstr).
					ls.hdr.SetWhite(si.collector.CurrentWhite())
					ls.hdr.SetAge(arena.AgeNew)
				}
				return ls, true
			}
			ref = ls.HNext
		}
	}
	return nil, false
}

// maybeCloneOnPressure clones s onto the Go heap before an allocation that may trigger
// emergency GC, only when s aliases an Arena slot and the retry can plausibly fit within
// the memory limit (so Go-heap strings and inevitably over-limit strings incur zero copy).
func (si *stringInterner) maybeCloneOnPressure(a *arena.Arena, total int, s string) (string, error) {
	if len(s) == 0 || a.CanAllocFast(total) {
		return s, nil
	}
	liveDelta, metaDelta, ok := a.AllocCost(total)
	if !ok {
		return "", arena.ErrOutOfMemory
	}
	if !si.ledger.CanFit(liveDelta+metaDelta) && liveDelta <= si.ledger.Limit() && a.OwnsStringData(s) {
		return strings.Clone(s), nil
	}
	return s, nil
}

// Intern returns a canonical *LuaString for short strings (<= 40 bytes) or allocates a long
// string inside the per-State noscan Arena, returning an error instead of panicking or falling
// back to a NullRef transient string when Arena allocation fails.
func (si *stringInterner) Intern(s string) (*LuaString, error) {
	return si.internInTx(nil, s)
}

func (si *stringInterner) internInTx(tx *arena.ReserveTx, s string) (*LuaString, error) {
	if len(s) <= maxShortStringLen {
		h := hashString(s, si.seed)
		if ls, ok := si.lookupShortHashed(s, h, true); ok {
			return ls, nil
		}
		a := si.activeArena()
		total := luaStringHeaderSize + len(s)
		var localTx arena.ReserveTx
		if tx == nil && si.ledger != nil && si.ledger.Limit() > 0 {
			if bucketDelta := si.nextBucketGrowDelta(); bucketDelta > 0 {
				liveDelta, metaDelta, ok := a.AllocCost(total)
				if !ok {
					return nil, arena.ErrOutOfMemory
				}
				need := liveDelta + metaDelta + bucketDelta
				if !si.ledger.CanFit(need) {
					if len(s) > 0 && liveDelta <= si.ledger.Limit() && a.OwnsStringData(s) {
						s = strings.Clone(s)
					}
					if !si.ledger.TryEmergencyGC() {
						return nil, arena.ErrOutOfMemory
					}
					if ls, ok := si.lookupShortHashed(s, h, true); ok {
						return ls, nil
					}
					bucketDelta = si.nextBucketGrowDelta()
					liveDelta, metaDelta, ok = a.AllocCost(total)
					if !ok {
						return nil, arena.ErrOutOfMemory
					}
					need = liveDelta + metaDelta + bucketDelta
				}
				localTx, ok = si.ledger.BeginReserveNoGC(need, 0)
				if !ok {
					return nil, arena.ErrOutOfMemory
				}
				defer localTx.Release(si.ledger)
				tx = &localTx
			} else {
				var err error
				if s, err = si.maybeCloneOnPressure(a, total, s); err != nil {
					return nil, err
				}
			}
		}
		var (
			ref arena.ObjRef
			err error
		)
		if si.bootstrapping {
			ref, err = si.bootArena.AllocGCInTx(tx, total, gcKindShortStr, arena.MarkWhite0)
		} else if tx != nil {
			ref, err = si.collector.AllocInTx(tx, total, gcKindShortStr)
		} else {
			ref, err = si.collector.Alloc(total, gcKindShortStr)
		}
		if err != nil {
			return nil, err
		}
		ls := arena.AsSmall[LuaString](a, ref)
		ls.ID = si.nextID
		si.nextID++
		ls.Hash = h
		ls.Len = uint64(len(s))
		ls.self = ref
		if si.bootstrapping {
			ls.hdr.Flags |= strFlagFixed
			ls.hdr.Next = si.bootAll
			si.bootAll = ref
		}
		if len(s) > 0 {
			copy(a.Bytes(ref, total)[luaStringHeaderSize:], s)
		}
		if len(si.buckets) == 0 {
			if !si.resizeBucketsInTx(tx, minStrBuckets) {
				return nil, arena.ErrOutOfMemory
			}
		} else if int(si.nuse) >= len(si.buckets) {
			if !si.resizeBucketsInTx(tx, len(si.buckets)*2) && tx != nil && tx.Active() {
				return nil, arena.ErrOutOfMemory
			}
		}
		idx := h & uint32(len(si.buckets)-1)
		ls.HNext = si.buckets[idx]
		si.buckets[idx] = ref
		si.nuse++
		return ls, nil
	}
	if len(s) > maxLuaStringLen {
		return nil, arena.ErrOutOfMemory
	}
	total := luaStringHeaderSize + len(s)
	a := si.activeArena()
	if tx == nil && si.ledger != nil && si.ledger.Limit() > 0 {
		var err error
		if s, err = si.maybeCloneOnPressure(a, total, s); err != nil {
			return nil, err
		}
	}
	var (
		ref arena.ObjRef
		err error
	)
	if si.bootstrapping {
		ref, err = si.bootArena.AllocGCInTx(tx, total, gcKindLongStr, arena.MarkWhite0)
	} else if tx != nil {
		ref, err = si.collector.AllocInTx(tx, total, gcKindLongStr)
	} else {
		ref, err = si.collector.Alloc(total, gcKindLongStr)
	}
	if err != nil {
		return nil, err
	}
	ls := arena.AsFast[LuaString](a, ref)
	ls.Len = uint64(len(s))
	ls.self = ref
	if si.bootstrapping {
		ls.hdr.Flags |= strFlagFixed
		ls.hdr.Next = si.bootAll
		si.bootAll = ref
	}
	if len(s) > 0 {
		copy(a.Bytes(ref, total)[luaStringHeaderSize:], s)
	}
	return ls, nil
}

// fixedErrorString reads an error string retained for the lifetime of the State.
// These strings are populated during bootstrap, before memory limits apply.
func (si *stringInterner) fixedErrorString(msg string) *LuaString {
	ls, _ := si.lookupExistingShort(msg)
	return ls
}
