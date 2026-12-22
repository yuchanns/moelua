package vm

import (
	"encoding/binary"
	"hash/maphash"
	"math"
	"math/bits"
	"math/rand/v2"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/compiler"
	"github.com/yuchanns/moelua/internal/arena"
)

const maxShortStringLen = 40

const (
	strFlagFixed    uint8 = 1 << 0 // frozen template string or stack-allocated transient string
	strFlagUnhashed uint8 = 1 << 7 // Hash field not yet computed (0 on short & hashed long strings)
)

// newStrSeed generates an independent per-State random string-hash seed using math/rand/v2.
func newStrSeed() uint32 {
	return rand.Uint32()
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
	Hash  uint32         // 4B: luaS_hash (eager for short; owning seed until strFlagUnhashed is cleared for long)
	HNext arena.ObjRef   // 4B: intrusive hash bucket chain (short buckets, or read-only frozen long index)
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
	ls.hdr.Flags = strFlagFixed | strFlagUnhashed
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

// luaSHash computes the PUC-Rio Lua 5.5.1 shift-xor-add string hash (lstring.c:luaS_hash).
func luaSHash(s string, seed uint32) uint32 {
	h := seed ^ uint32(len(s))
	for i := len(s); i > 0; i-- {
		h ^= (h << 5) + (h >> 2) + uint32(s[i-1])
	}
	return h
}

const (
	minStrBuckets = 32
	maxStrBuckets = arena.MaxAllocSize / int(unsafe.Sizeof(arena.ObjRef(0)))
)

// frozenStringTable holds the immutable short-string bucket directory, live reachable
// frozen long-string index, and Bloom pre-filters shared read-only across all States
// cloned from a Template (0 B per cloned State). Short buckets and the 2-bit register-blocked
// short Bloom filter are both indexed by the full-byte inline word-wise hash
// (frozenHashSmall/frozenHash16/frozenHashWide) under shortSeed so frozen hits compute one
// hash while dynamic siblings differing at any byte avoid probing the frozen index. Long
// buckets use hash/maphash.String under longSeed, while every frozen LuaString retains its
// canonical PUC-Rio luaS_hash in LuaString.Hash.
type frozenStringTable struct {
	buckets     []arena.ObjRef
	longBuckets []arena.ObjRef
	shortSeed   uint64
	longSeed    maphash.Seed
	bloom       [256]uint64
	longBloom   [64]uint64
}

const (
	frozenMix1 = 0x9e3779b97f4a7c15
	frozenMix2 = 0xff51afd7ed558ccd
)

// frozenHashSmall hashes a short string slice of length < 8 (all bytes) for read-only
// Template Bloom filtering and short-bucket lookup (kept under Go's inline budget).
func frozenHashSmall(b []byte, seed uint64) uint64 {
	n := len(b)
	var v uint64
	if n >= 4 {
		v = uint64(binary.LittleEndian.Uint32(b)) | uint64(binary.LittleEndian.Uint32(b[n-4:]))<<32
	} else if n > 0 {
		v = uint64(b[0]) | uint64(b[n>>1])<<8 | uint64(b[n-1])<<16
	}
	hi, lo := bits.Mul64(v^seed, frozenMix1^uint64(n))
	return hi ^ lo
}

// frozenHash16 hashes a short string slice of length 8..16 (all bytes) for read-only
// Template Bloom filtering and short-bucket lookup (kept under Go's inline budget).
func frozenHash16(b []byte, seed uint64) uint64 {
	n := len(b)
	hi, lo := bits.Mul64(binary.LittleEndian.Uint64(b)^seed, binary.LittleEndian.Uint64(b[n-8:])^(seed^frozenMix1^uint64(n)))
	return hi ^ lo
}

// frozenHashWide hashes a short string slice of length 17..40 (all bytes) for read-only
// Template Bloom filtering and short-bucket lookup (kept under Go's inline budget).
func frozenHashWide(b []byte, seed uint64) uint64 {
	n := len(b)
	a := binary.LittleEndian.Uint64(b) ^ bits.RotateLeft64(binary.LittleEndian.Uint64(b[8:]), 17)
	c := binary.LittleEndian.Uint64(b[n-16:]) ^ bits.RotateLeft64(binary.LittleEndian.Uint64(b[n-8:]), 29)
	if n > 32 {
		a ^= binary.LittleEndian.Uint64(b[16:]) * frozenMix2
	}
	hi, lo := bits.Mul64(a^seed, c^(seed+uint64(n)))
	return hi ^ lo
}

func (ft *frozenStringTable) addBloomHash(h uint64) {
	ft.bloom[h>>56] |= (uint64(1) << ((h >> 44) & 63)) | (uint64(1) << ((h >> 50) & 63))
}

func (ft *frozenStringTable) bloomHas(h uint64) bool {
	m := (uint64(1) << ((h >> 44) & 63)) | (uint64(1) << ((h >> 50) & 63))
	return ft.bloom[h>>56]&m == m
}

func frozenLongBloomKey(s string) uint32 {
	n := len(s)
	p := unsafe.Pointer(unsafe.StringData(s))
	k := uint32(n) ^ (uint32(n) >> 6) ^ uint32(*(*byte)(p))<<8 ^ uint32(*(*byte)(unsafe.Add(p, n-1)))<<16 ^ uint32(*(*byte)(unsafe.Add(p, uintptr(n)>>1)))<<24
	return k * 0x9e3779b1
}

func (ft *frozenStringTable) addLongBloom(s string) {
	k := frozenLongBloomKey(s)
	ft.longBloom[k>>26] |= uint64(1) << ((k >> 20) & 63)
}

func (ft *frozenStringTable) mayContainLong(s string) bool {
	k := frozenLongBloomKey(s)
	return ft.longBloom[k>>26]&(uint64(1)<<((k>>20)&63)) != 0
}

type stringInterner struct {
	// Immutable read-only frozen template arena and short-string lookup table (shared across States).
	// Owned by Template.strArena; never mutated or freed by cloned States.
	frozenArena *arena.Arena
	frozen      *frozenStringTable
	tms         *[tmCount]*LuaString

	// Per-State dynamic Arena + Collector + Ledger, or bootstrap Arena while bootstrapping.
	// Short-string hash buckets (bucketsRef) are allocated directly inside the owning Arena
	// (bootArena during bootstrap, State.arena after cloning); buckets is a non-owning view.
	arena     *arena.Arena
	collector *arena.Collector
	ledger    *arena.Ledger
	bootArena *arena.Arena
	buckets   []arena.ObjRef

	nextID     uint64
	seed       uint32
	bucketsRef arena.ObjRef
	bootAll    arena.ObjRef
	nuse       int32 // count of live dynamic short strings in buckets
}

func (si *stringInterner) isBootstrapping() bool {
	return si.bootArena != nil
}

var fixedErrMsgs = [...]string{
	"not enough memory",
	"C stack overflow",
	"<no error object>",
	"error in error handling",
	"interrupted!",
	"variable '?' got a non-closable value",
}

func (si *stringInterner) initBootstrap(boot *arena.Arena, ledger *arena.Ledger) error {
	*si = stringInterner{
		seed:        newStrSeed(),
		nextID:      1,
		frozenArena: boot,
		arena:       boot,
		bootArena:   boot,
		ledger:      ledger,
		tms:         new([tmCount]*LuaString),
	}
	for _, msg := range fixedErrMsgs {
		if _, err := si.Intern(msg); err != nil {
			return err
		}
	}
	for i := range tmCount {
		ls, err := si.Intern(tmNames[i])
		if err != nil {
			return err
		}
		si.tms[i] = ls
	}
	// Permanently intern _ENV and all 23 Lua 5.5.1 reserved words (matching lstate.c:219 / llex.c:luaX_init).
	if _, err := si.Intern("_ENV"); err != nil {
		return err
	}
	for kw := range compiler.ReservedWords() {
		if _, err := si.Intern(kw); err != nil {
			return err
		}
	}
	return nil
}

// rehashBuckets re-indexes intrusive short-string chains in buckets between osize and nsize
// (matching PUC-Rio lstring.c:tablerehash). Both osize and nsize must be powers of two.
func rehashBuckets(a *arena.Arena, buckets []arena.ObjRef, osize, nsize int) {
	for i := osize; i < nsize; i++ {
		buckets[i] = arena.NullRef
	}
	mask := uint32(nsize - 1)
	for i := range osize {
		ref := buckets[i]
		buckets[i] = arena.NullRef
		for ref != arena.NullRef {
			ls := arena.AsSmall[LuaString](a, ref)
			next := ls.HNext
			idx := ls.Hash & mask
			ls.HNext = buckets[idx]
			buckets[idx] = ref
			ref = next
		}
	}
}

func (si *stringInterner) initBucketsInTx(tx *arena.ReserveTx, size int) bool {
	a := si.arena
	ref, err := a.AllocInTx(tx, size*int(unsafe.Sizeof(arena.ObjRef(0))), true)
	if err != nil {
		return false
	}
	si.bucketsRef = ref
	si.buckets = arena.SliceFast[arena.ObjRef](a, ref, 0, size)
	return true
}

// pregrowBucketsInTx pre-allocates or grows the short-string bucket table inside an
// active ReserveTx whose batch cost already includes target buckets (caller guarantees
// len(si.buckets) < target <= maxStrBuckets). When replacing an existing bucket table,
// the old ObjRef is returned for the caller to free from si.arena after all transaction
// allocations finish so slab/page availability matches AllocBatchCost exactly.
func (si *stringInterner) pregrowBucketsInTx(tx *arena.ReserveTx, target int) (arena.ObjRef, bool) {
	if si.bucketsRef == arena.NullRef {
		return arena.NullRef, si.initBucketsInTx(tx, target)
	}
	a := si.arena
	newRef, err := a.AllocInTx(tx, target*int(unsafe.Sizeof(arena.ObjRef(0))), false)
	if err != nil {
		return arena.NullRef, false
	}
	newBuckets := arena.SliceFast[arena.ObjRef](a, newRef, 0, target)
	copy(newBuckets, si.buckets)
	rehashBuckets(a, newBuckets, len(si.buckets), target)
	oldRef := si.bucketsRef
	si.bucketsRef = newRef
	si.buckets = newBuckets
	return oldRef, true
}

// resizeBuckets grows or shrinks the Arena-backed short-string bucket table
// (matching PUC-Rio lstring.c:luaS_resize). Callers must ensure si.arena != nil,
// si.bucketsRef != arena.NullRef, minStrBuckets <= newSize <= maxStrBuckets, and
// newSize != len(si.buckets). On allocation failure, the original bucket array and
// every intrusive chain are preserved intact.
func (si *stringInterner) resizeBuckets(newSize int, allowEmergencyGC bool) bool {
	a := si.arena
	osize := len(si.buckets)
	if newSize < osize {
		rehashBuckets(a, si.buckets, osize, newSize)
	}
	if !allowEmergencyGC && si.ledger != nil {
		si.ledger.EnterStopEmergency()
		defer si.ledger.LeaveStopEmergency()
	}
	elemSize := int(unsafe.Sizeof(arena.ObjRef(0)))
	copyBytes := min(osize, newSize) * elemSize
	newRef, err := a.Realloc(si.bucketsRef, copyBytes, newSize*elemSize, false)
	if err != nil {
		if newSize < osize {
			rehashBuckets(a, si.buckets, newSize, osize)
		}
		return false
	}
	si.bucketsRef = newRef
	si.buckets = arena.SliceFast[arena.ObjRef](a, newRef, 0, newSize)
	if newSize > osize {
		rehashBuckets(a, si.buckets, osize, newSize)
	}
	return true
}

// FreezeBootstrap seals all bootstrap strings, short buckets, and the read-only live
// frozen long-string index inside bootArena into a compacted Arena snapshot for Template,
// detaching bootArena from si.
func (si *stringInterner) FreezeBootstrap(liveLongs []arena.ObjRef) (*arena.Arena, *frozenStringTable, error) {
	want := minStrBuckets
	for want < int(si.nuse)*2 && want <= maxStrBuckets/2 {
		want <<= 1
	}
	elemSize := int(unsafe.Sizeof(arena.ObjRef(0)))
	var (
		longBucketsRef arena.ObjRef
		longCap        int
	)
	if len(liveLongs) > 0 {
		longCap = 16
		for longCap < len(liveLongs)*2 && longCap <= maxStrBuckets/2 {
			longCap <<= 1
		}
		ref, err := si.bootArena.AllocZeroed(longCap * elemSize)
		if err != nil {
			return nil, nil, err
		}
		longBucketsRef = ref
	}
	if want > len(si.buckets) {
		newRef, err := si.bootArena.Realloc(si.bucketsRef, 0, want*elemSize, true)
		if err != nil {
			if longBucketsRef != arena.NullRef {
				si.bootArena.Free(longBucketsRef)
			}
			return nil, nil, err
		}
		si.bucketsRef = newRef
		si.buckets = arena.SliceFast[arena.ObjRef](si.bootArena, newRef, 0, want)
	} else {
		clear(si.buckets)
	}
	ft := &frozenStringTable{
		shortSeed: rand.Uint64(),
	}
	shortMask := uint64(len(si.buckets) - 1)
	for ref := si.bootAll; ref != arena.NullRef; {
		ls := arena.AsFast[LuaString](si.bootArena, ref)
		if ls.IsShort() {
			str := ls.Str()
			n := len(str)
			sb := unsafe.Slice(unsafe.StringData(str), n)
			var fh uint64
			if n < 8 {
				fh = frozenHashSmall(sb, ft.shortSeed)
			} else if n <= 16 {
				fh = frozenHash16(sb, ft.shortSeed)
			} else {
				fh = frozenHashWide(sb, ft.shortSeed)
			}
			ft.addBloomHash(fh)
			idx := fh & shortMask
			ls.HNext = si.buckets[idx]
			si.buckets[idx] = ref
		} else if ls.hdr.Flags&strFlagUnhashed != 0 {
			ls.Hash = luaSHash(ls.Str(), si.seed)
			ls.hdr.Flags &^= strFlagUnhashed
		}
		ref = ls.hdr.Next
	}
	if longBucketsRef != arena.NullRef {
		ft.longSeed = maphash.MakeSeed()
		longBuckets := arena.SliceFast[arena.ObjRef](si.bootArena, longBucketsRef, 0, longCap)
		mask := uint64(longCap - 1)
		for _, lref := range liveLongs {
			ls := arena.AsFast[LuaString](si.bootArena, lref)
			str := ls.Str()
			idx := maphash.String(ft.longSeed, str) & mask
			dup := false
			for cur := longBuckets[idx]; cur != arena.NullRef; {
				other := arena.AsFast[LuaString](si.bootArena, cur)
				if other.Len == ls.Len && other.Str() == str {
					dup = true
					break
				}
				cur = other.HNext
			}
			if !dup {
				ls.HNext = longBuckets[idx]
				longBuckets[idx] = lref
				ft.addLongBloom(str)
			}
		}
	}
	strArena := si.bootArena
	bucketsRef := si.bucketsRef
	bucketsLen := len(si.buckets)

	strArena.CompactSnapshot()
	strArena.UnbindLedger()
	ft.buckets = arena.SliceFast[arena.ObjRef](strArena, bucketsRef, 0, bucketsLen)
	if longBucketsRef != arena.NullRef {
		ft.longBuckets = arena.SliceFast[arena.ObjRef](strArena, longBucketsRef, 0, longCap)
	}

	si.arena = nil
	si.bootArena = nil
	si.bucketsRef = arena.NullRef
	si.buckets = nil
	si.nuse = 0
	si.bootAll = arena.NullRef
	return strArena, ft, nil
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

// growBucketsIfNeeded performs deferred best-effort bucket growth after a
// transactional Load finishes, without triggering emergency GC.
func (si *stringInterner) growBucketsIfNeeded() {
	if len(si.buckets) == 0 || int(si.nuse) <= len(si.buckets) {
		return
	}
	target := len(si.buckets)
	for target < int(si.nuse) && target <= maxStrBuckets/2 {
		target *= 2
	}
	for target > len(si.buckets) {
		if si.resizeBuckets(target, false) {
			return
		}
		target /= 2
	}
}

// checkSizes shrinks the dynamic short-string hash table when sparsely populated
// (matching PUC-Rio lgc.c:checkSizes).
func (si *stringInterner) checkSizes() {
	if si.isBootstrapping() || si.bucketsRef == arena.NullRef {
		return
	}
	if len(si.buckets) > minStrBuckets && int(si.nuse) < len(si.buckets)/4 {
		si.resizeBuckets(len(si.buckets)/2, false)
	}
}

// LiveDynamicShort returns the number of live dynamic short strings in this State.
func (si *stringInterner) LiveDynamicShort() int {
	return int(si.nuse)
}

// Close releases per-State string bucket storage (or bootArena if bootstrap aborted).
func (si *stringInterner) Close() {
	if si.bootArena != nil {
		si.bootArena.Close()
		si.bootArena = nil
		si.bootAll = arena.NullRef
	} else if si.arena != nil && si.bucketsRef != arena.NullRef {
		si.arena.Free(si.bucketsRef)
	}
	si.bucketsRef = arena.NullRef
	si.buckets = nil
	si.nuse = 0
	si.arena = nil
	si.collector = nil
	si.ledger = nil
}

// hashStr returns ls's canonical hash in State s:
//   - Short strings and already-hashed long strings return ls.Hash in one bit check.
//   - Frozen template long strings are prehashed under Template's seed before FreezeBootstrap.
//   - Unhashed dynamic/transient long strings check Template's read-only live frozen
//     long-string index first so equal-content frozen and dynamic long strings share one
//     canonical hash and probe chain; all other dynamic long strings hash with s's own seed.
func (s *State) hashStr(ls *LuaString) uint32 {
	if ls.hdr.Flags&strFlagUnhashed == 0 {
		return ls.Hash
	}
	return s.hashLongStr(ls)
}

func shortEq8(ab, sb []byte) bool {
	n := len(sb)
	if binary.LittleEndian.Uint64(ab) != binary.LittleEndian.Uint64(sb) ||
		binary.LittleEndian.Uint64(ab[n-8:]) != binary.LittleEndian.Uint64(sb[n-8:]) {
		return false
	}
	for i := 8; i < n-8; i += 8 {
		if binary.LittleEndian.Uint64(ab[i:]) != binary.LittleEndian.Uint64(sb[i:]) {
			return false
		}
	}
	return true
}

func shortEqSmall(ab, sb []byte) bool {
	n := len(sb)
	if n >= 4 {
		return binary.LittleEndian.Uint32(ab) == binary.LittleEndian.Uint32(sb) &&
			binary.LittleEndian.Uint32(ab[n-4:]) == binary.LittleEndian.Uint32(sb[n-4:])
	}
	return ab[0] == sb[0] && ab[n>>1] == sb[n>>1] && ab[n-1] == sb[n-1]
}

// findLong probes the immutable Template frozen long-string index keyed by maphash.String
// so long-string lookups avoid running a second luaSHash pass while every frozen LuaString
// retains its canonical PUC-Rio luaS_hash in ls.Hash.
//
//go:noinline
func (ft *frozenStringTable) findLong(a *arena.Arena, s string) *LuaString {
	idx := uint(maphash.String(ft.longSeed, s)) & uint(len(ft.longBuckets)-1)
	for ref := ft.longBuckets[idx]; ref != arena.NullRef; {
		ls := arena.AsFast[LuaString](a, ref)
		if ls.Len == uint64(len(s)) && ls.Str() == s {
			return ls
		}
		ref = ls.HNext
	}
	return nil
}

//go:noinline
func (s *State) hashLongStr(ls *LuaString) uint32 {
	str := ls.Str()
	if ft := s.intern.frozen; ft != nil && len(ft.longBuckets) > 0 && ft.mayContainLong(str) {
		if fls := ft.findLong(s.intern.frozenArena, str); fls != nil {
			fh := fls.Hash
			if ls.self != arena.NullRef {
				ls.Hash = fh
				ls.hdr.Flags &^= strFlagUnhashed
			}
			return fh
		}
	}
	if ls.self == arena.NullRef {
		return luaSHash(str, s.intern.seed)
	}
	h := luaSHash(str, ls.Hash)
	ls.Hash = h
	ls.hdr.Flags &^= strFlagUnhashed
	return h
}

//go:noinline
func (si *stringInterner) resurrectShort(ls *LuaString) {
	// Resurrect dead-but-unswept short string during incremental sweep (lstring.c:internshrstr).
	ls.hdr.SetWhite(si.collector.CurrentWhite())
	ls.hdr.SetAge(arena.AgeNew)
}

// findShort probes the immutable Template frozen short-string index (guarded by its
// 2-bit register-blocked Bloom pre-filter when dynamic buckets exist, with the frozen
// bucket walk inlined to avoid an extra call frame on stdlib/global hits) and then the
// State's dynamic short-string buckets in a single out-of-line call.
// Shared by read-only LookupString (resurrect=false) and interning (resurrect=true).
//
//go:noinline
func (si *stringInterner) findShort(s string, resurrect bool) (*LuaString, uint32) {
	n := len(s)
	sb := unsafe.Slice(unsafe.StringData(s), n)
	if ft := si.frozen; ft != nil {
		var fh uint64
		if n < 8 {
			fh = frozenHashSmall(sb, ft.shortSeed)
		} else if n <= 16 {
			fh = frozenHash16(sb, ft.shortSeed)
		} else {
			fh = frozenHashWide(sb, ft.shortSeed)
		}
		if len(si.buckets) == 0 || ft.bloomHas(fh) {
			fa := si.frozenArena
			fb := ft.buckets
			for ref := fb[uint(fh)&uint(len(fb)-1)]; ref != arena.NullRef; {
				fls := arena.AsSmall[LuaString](fa, ref)
				if fls.Len == uint64(n) {
					if n == 0 {
						return fls, 0
					}
					ab := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(fls), luaStringHeaderSize)), n)
					if (n >= 8 && shortEq8(ab, sb)) || (n < 8 && shortEqSmall(ab, sb)) {
						return fls, 0
					}
				}
				ref = fls.HNext
			}
		}
	}
	if len(si.buckets) == 0 {
		return nil, 0
	}
	var h uint32
	if n == 1 {
		h = si.seed ^ 1
		h ^= (h << 5) + (h >> 2) + uint32(s[0])
	} else if n == 2 {
		h = si.seed ^ 2
		h ^= (h << 5) + (h >> 2) + uint32(s[1])
		h ^= (h << 5) + (h >> 2) + uint32(s[0])
	} else {
		h = luaSHash(s, si.seed)
	}
	buckets := si.buckets
	a := si.arena
	for ref := buckets[uint(h)&uint(len(buckets)-1)]; ref != arena.NullRef; {
		ls := arena.AsSmall[LuaString](a, ref)
		if ls.Hash == h && ls.Len == uint64(n) {
			matched := n == 0
			if !matched {
				p := unsafe.Add(unsafe.Pointer(ls), luaStringHeaderSize)
				if n == 1 {
					matched = *(*byte)(p) == s[0]
				} else if n == 2 {
					matched = *(*byte)(p) == s[0] && *(*byte)(unsafe.Add(p, 1)) == s[1]
				} else {
					ab := unsafe.Slice((*byte)(p), n)
					matched = (n >= 8 && shortEq8(ab, sb)) || (n < 8 && shortEqSmall(ab, sb))
				}
			}
			if matched {
				if resurrect && si.collector != nil && ls.hdr.IsDead(si.collector.OtherWhite()) {
					si.resurrectShort(ls)
				}
				return ls, h
			}
		}
		ref = ls.HNext
	}
	return nil, h
}

// lookupExistingShort returns an already-interned short *LuaString if present
// without allocating or mutating GC headers.
func (si *stringInterner) lookupExistingShort(s string) (*LuaString, bool) {
	if len(s) > maxShortStringLen {
		return nil, false
	}
	ls, _ := si.findShort(s, false)
	return ls, ls != nil
}

// maybeCloneOnPressure clones s onto the Go heap before an allocation that may trigger
// emergency GC, only when s aliases an Arena slot and the retry can plausibly fit within
// the memory limit or a custom MemoryResource is active (so Go-heap strings and inevitably
// over-limit strings incur zero copy).
func (si *stringInterner) maybeCloneOnPressure(a *arena.Arena, total int, s string) (string, error) {
	if len(s) == 0 || a.CanAllocFast(total) {
		return s, nil
	}
	liveDelta, metaDelta, ok := a.AllocCost(total)
	if !ok {
		return "", arena.ErrOutOfMemory
	}
	if (a.HasResource() || (!si.ledger.CanFit(liveDelta+metaDelta) && liveDelta+metaDelta <= si.ledger.Limit())) && a.OwnsStringData(s) {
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

//go:noinline
func (si *stringInterner) internMiss(tx *arena.ReserveTx, s string, h uint32) (*LuaString, error) {
	var (
		ls  *LuaString
		err error
	)
	if len(s) > maxShortStringLen {
		ls, err = si.internLong(tx, s)
	} else if len(si.buckets) == 0 {
		ls, err = si.internFirstShort(tx, s)
	} else {
		ls, err = si.internShortMiss(tx, s, h)
	}
	if err != nil {
		return nil, si.memError()
	}
	return ls, nil
}

func (si *stringInterner) internInTx(tx *arena.ReserveTx, s string) (*LuaString, error) {
	var h uint32
	if len(s) <= maxShortStringLen {
		var ls *LuaString
		if ls, h = si.findShort(s, true); ls != nil {
			return ls, nil
		}
	}
	return si.internMiss(tx, s, h)
}

//go:noinline
func (si *stringInterner) internFirstShort(tx *arena.ReserveTx, s string) (*LuaString, error) {
	h := luaSHash(s, si.seed)
	a := si.arena
	total := luaStringHeaderSize + len(s)
	initBytes := minStrBuckets * int(unsafe.Sizeof(arena.ObjRef(0)))
	if tx == nil && si.ledger != nil && (si.ledger.Limit() > 0 || a.HasResource()) {
		for attempt := 0; ; attempt++ {
			var localTx arena.ReserveTx
			gcTried := attempt > 0
			if si.ledger.Limit() > 0 {
				liveDelta, metaDelta, ok := a.AllocBatchCost(initBytes, total)
				if !ok {
					return nil, arena.ErrOutOfMemory
				}
				need := liveDelta + metaDelta
				if !si.ledger.CanFit(need) {
					if gcTried {
						return nil, arena.ErrOutOfMemory
					}
					if len(s) > 0 && liveDelta <= si.ledger.Limit() && a.OwnsStringData(s) {
						s = strings.Clone(s)
					}
					if !si.ledger.TryEmergencyGC() {
						return nil, arena.ErrOutOfMemory
					}
					gcTried = true
					if si.bucketsRef != arena.NullRef {
						return si.internInTx(nil, s)
					}
					liveDelta, metaDelta, ok = a.AllocBatchCost(initBytes, total)
					if !ok {
						return nil, arena.ErrOutOfMemory
					}
					need = liveDelta + metaDelta
				}
				localTx, ok = si.ledger.BeginReserveNoGC(need, 0)
				if !ok {
					return nil, arena.ErrOutOfMemory
				}
			} else {
				localTx, _ = si.ledger.BeginReserveNoGC(0, 0)
			}
			var ls *LuaString
			var err error
			if !si.initBucketsInTx(&localTx, minStrBuckets) {
				err = arena.ErrOutOfMemory
			} else {
				ls, err = si.internShortMiss(&localTx, s, h)
				if err != nil && si.nuse == 0 && si.bucketsRef != arena.NullRef {
					a.Free(si.bucketsRef)
					si.bucketsRef = arena.NullRef
					si.buckets = nil
				}
			}
			localTx.Release(si.ledger)
			if err == nil {
				return ls, nil
			}
			if !gcTried && a.HasResource() {
				if len(s) > 0 && a.OwnsStringData(s) {
					s = strings.Clone(s)
				}
				if si.ledger.TryEmergencyGC() {
					if si.bucketsRef != arena.NullRef {
						return si.internInTx(nil, s)
					}
					continue
				}
			}
			return nil, err
		}
	}
	if !si.initBucketsInTx(tx, minStrBuckets) {
		return nil, arena.ErrOutOfMemory
	}
	ls, err := si.internShortMiss(tx, s, h)
	if err != nil {
		if si.nuse == 0 && si.bucketsRef != arena.NullRef {
			a.Free(si.bucketsRef)
			si.bucketsRef = arena.NullRef
			si.buckets = nil
		}
		return nil, err
	}
	return ls, nil
}

//go:noinline
func (si *stringInterner) internShortMiss(tx *arena.ReserveTx, s string, h uint32) (*LuaString, error) {
	a := si.arena
	total := luaStringHeaderSize + len(s)
	if si.nuse == math.MaxInt32 {
		if tx == nil && si.ledger != nil {
			if len(s) > 0 && a.OwnsStringData(s) {
				s = strings.Clone(s)
			}
			si.ledger.TryEmergencyGC()
		}
		if si.nuse == math.MaxInt32 {
			return nil, arena.ErrOutOfMemory
		}
	}
	if (tx == nil || !tx.Active()) && int(si.nuse) >= len(si.buckets) && len(si.buckets) <= maxStrBuckets/2 {
		newSize := len(si.buckets) * 2
		if si.ledger != nil && (si.ledger.Limit() > 0 || a.HasResource()) && len(s) > 0 {
			liveD, metaD, ok := a.ReallocCost(si.bucketsRef, newSize*int(unsafe.Sizeof(arena.ObjRef(0))))
			if (a.HasResource() || !ok || !si.ledger.CanFitRealloc(liveD+metaD)) && a.OwnsStringData(s) {
				s = strings.Clone(s)
			}
		}
		// Best-effort growth matching lstring.c:luaS_resize — if allocation fails,
		// keep the existing bucket array intact and still intern s if it fits.
		_ = si.resizeBuckets(newSize, true)
	}
	if tx == nil && si.ledger != nil && (si.ledger.Limit() > 0 || a.HasResource()) {
		var err error
		if s, err = si.maybeCloneOnPressure(a, total, s); err != nil {
			return nil, err
		}
	}
	var (
		ref arena.ObjRef
		err error
	)
	if si.isBootstrapping() {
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
	if si.isBootstrapping() {
		ls.hdr.Flags |= strFlagFixed
		ls.hdr.Next = si.bootAll
		si.bootAll = ref
	}
	if len(s) > 0 {
		copy(a.Bytes(ref, total)[luaStringHeaderSize:], s)
	}
	idx := h & uint32(len(si.buckets)-1)
	ls.HNext = si.buckets[idx]
	si.buckets[idx] = ref
	si.nuse++
	return ls, nil
}

//go:noinline
func (si *stringInterner) internLong(tx *arena.ReserveTx, s string) (*LuaString, error) {
	if len(s) > maxLuaStringLen {
		return nil, arena.ErrOutOfMemory
	}
	total := luaStringHeaderSize + len(s)
	a := si.arena
	if tx == nil && si.ledger != nil && (si.ledger.Limit() > 0 || a.HasResource()) {
		var err error
		if s, err = si.maybeCloneOnPressure(a, total, s); err != nil {
			return nil, err
		}
	}
	var (
		ref arena.ObjRef
		err error
	)
	if si.isBootstrapping() {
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
	ls.Hash = si.seed
	ls.hdr.Flags |= strFlagUnhashed
	ls.Len = uint64(len(s))
	ls.self = ref
	if si.isBootstrapping() {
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
// Bootstrap interns these first under the active limit; callers fall back to
// newOutOfMemoryError when bootstrap fails before the string is interned.
func (si *stringInterner) fixedErrorString(msg string) *LuaString {
	ls, _ := si.lookupExistingShort(msg)
	return ls
}

func newOutOfMemoryError() *LuaError {
	return &LuaError{
		Val:    NilValue(),
		msg:    "not enough memory",
		hasMsg: true,
		kind:   ErrorMemory,
	}
}

func (si *stringInterner) memError() *LuaError {
	ls := si.fixedErrorString("not enough memory")
	if ls == nil {
		return newOutOfMemoryError()
	}
	return &LuaError{
		Val:    StringValue(ls),
		msg:    "not enough memory",
		hasMsg: true,
		kind:   ErrorMemory,
	}
}
