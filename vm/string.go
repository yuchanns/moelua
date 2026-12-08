package vm

import (
	"bytes"
	"hash/maphash"
	"io"
	"math"
	"math/rand/v2"
	"strings"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

const maxShortStringLen = 40

// luaLBufferSize matches PUC-Rio Lua 5.5.1 luaconf.h:LUAL_BUFFERSIZE
// (16 * sizeof(void*) * sizeof(lua_Number), 1024 bytes on 64-bit platforms).
// Library functions built on luaL_Buffer return regular Arena strings up to this size
// and external strings (triggering GCStep(len)) above it (lauxlib.c:624-644).
const luaLBufferSize = int(16 * unsafe.Sizeof(uintptr(0)) * unsafe.Sizeof(float64(0)))

const (
	strFlagFixed    uint8 = 1 << 0 // frozen process-wide stdlib string (immutable, never swept)
	strFlagExternal uint8 = 1 << 1 // external string stored in State.ext.extStrs (ID = 1-based slot)
)

// MakeSeed generates a randomized per-State string hash seed using Go's per-M
// lock-free ChaCha8 PRNG (matching luaL_makeseed without global lock contention).
func MakeSeed() uint32 {
	s := uint32(rand.Uint64())
	if s == 0 {
		s = 0x9e3779b9
	}
	return s
}

// globalStrSeed is initialized once per process from crypto/random maphash.MakeSeed()
// so frozen stdlib strings resist HashDoS while remaining cross-State shareable.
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
// or dedicated large span: 32-byte header followed immediately by Len inline payload bytes.
// ptrdata(LuaString) == 0 so Go's GC never scans Lua strings.
// Short strings (Len <= 40) are interned per State via intrusive HNext chains so ObjRef
// equality == string equality and hash/ID lookups never touch string bytes.
type LuaString struct {
	hdr   arena.GCHeader // 8B: Next (allgc list), Kind (short/long), Mark, Class, Flags
	ID    uint64         // 8B: monotonic short-string ID (short); exact 64-bit byte length (long)
	Hash  uint32         // 4B: FNV-1a hash (eager for short strings, lazy for long strings)
	Len   uint32         // 4B: exact byte length, or math.MaxUint32 sentinel when >= 4 GiB-1
	HNext arena.ObjRef   // 4B: intrusive hash bucket chain in stringInterner.buckets (short only)
	self  arena.ObjRef   // 4B: own ObjRef inside frozenArena (if strFlagFixed) or State.arena
}

const luaStringHeaderSize = int(unsafe.Sizeof(LuaString{}))

// stringAllocOverhead is the per-string memory charge on top of the payload:
// the LuaString header plus arena block bookkeeping.
const stringAllocOverhead = 48

// stringAllocBytes returns the memory charged for a string with n payload bytes.
func stringAllocBytes(n int64) int64 { return n + stringAllocOverhead }

const (
	_ = uint(32 - unsafe.Sizeof(LuaString{}))
	_ = uint(unsafe.Sizeof(LuaString{}) - 32)
)

// ByteLen returns the exact 64-bit byte length of an inline (non-external) LuaString
// without uint32 truncation. Short strings always have Len <= 40; inline long strings
// store their full 64-bit length in ID and set Len = math.MaxUint32 when >= 4 GiB-1.
func (ls *LuaString) ByteLen() int {
	if ls == nil {
		return 0
	}
	if ls.Len == math.MaxUint32 && ls.hdr.Flags&strFlagExternal == 0 {
		return int(ls.ID)
	}
	return int(ls.Len)
}

func (ls *LuaString) setLongLen(n int) {
	ls.ID = uint64(n)
	if uint64(n) >= math.MaxUint32 {
		ls.Len = math.MaxUint32
	} else {
		ls.Len = uint32(n)
	}
}

func setExtStrLen(ls *LuaString, n int) {
	if uint64(n) >= math.MaxUint32 {
		ls.Len = math.MaxUint32
	} else {
		ls.Len = uint32(n)
	}
}

// inlineStr returns a zero-copy string view of ls's inline Arena payload bytes.
// Only valid for non-external strings (short strings and ordinary inline long strings).
func (ls *LuaString) inlineStr() string {
	n := ls.ByteLen()
	if n == 0 {
		return ""
	}
	return unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(ls), luaStringHeaderSize)), n)
}

// strLen returns the exact 64-bit byte length of ls owned by s (including external strings).
func (s *State) strLen(ls *LuaString) int {
	if ls == nil {
		return 0
	}
	if ls.Len == math.MaxUint32 {
		if ls.hdr.Flags&strFlagExternal != 0 {
			return len(s.externalStrOf(ls))
		}
		return int(ls.ID)
	}
	return int(ls.Len)
}

// StringOf returns a zero-copy string view of ls owned by s (handling both inline Arena
// strings and per-State external strings without global state or locks).
// Host callers retaining the string beyond Lua GC or State.Close must copy via strings.Clone.
func (s *State) StringOf(ls *LuaString) string {
	if ls == nil || ls.Len == 0 {
		return ""
	}
	if ls.hdr.Flags&strFlagExternal != 0 {
		return s.externalStrOf(ls)
	}
	return unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(ls), luaStringHeaderSize)), ls.ByteLen())
}

//go:noinline
func (s *State) externalStrOf(ls *LuaString) string {
	if s == nil || s.ext == nil {
		return ""
	}
	idx := int(ls.ID)
	if idx <= 0 || idx >= len(s.ext.extStrs) {
		return ""
	}
	return s.ext.extStrs[idx].str
}

// strOf returns a zero-copy string view of string Value v owned by s.
func (s *State) strOf(v Value) string {
	return s.StringOf(s.asString(v))
}

// IsShort reports whether ls is an interned short string (Len <= 40).
func (ls *LuaString) IsShort() bool {
	return ls != nil && ls.hdr.Kind == gcKindShortStr
}

// IsFixed reports whether ls belongs to the immutable process-wide frozen stdlib arena.
func (ls *LuaString) IsFixed() bool {
	return ls != nil && ls.hdr.Flags&strFlagFixed != 0
}

// IsExternal reports whether ls is backed by per-State external storage.
func (ls *LuaString) IsExternal() bool {
	return ls != nil && ls.hdr.Flags&strFlagExternal != 0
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

const strHashCancelChunk = 4096
const strCmpCancelChunk = 65536
const strCloneCancelChunk = 65536

func indexByteWithCancel(src string, c byte, cancelFn func() error) (int, error) {
	if cancelFn == nil || len(src) <= strCloneCancelChunk {
		return strings.IndexByte(src, c), nil
	}
	for off := 0; off < len(src); off += strCloneCancelChunk {
		if off > 0 {
			if err := cancelFn(); err != nil {
				return -1, err
			}
		}
		end := min(off+strCloneCancelChunk, len(src))
		if idx := strings.IndexByte(src[off:end], c); idx >= 0 {
			return off + idx, nil
		}
	}
	return -1, nil
}

func containsByteWithCancel(src string, c byte, cancelFn func() error) (bool, error) {
	idx, err := indexByteWithCancel(src, c, cancelFn)
	return idx >= 0, err
}

// writeStringWithCancel appends src to sb in bounded 64 KiB chunks while polling cancelFn
// (zero overhead when cancelFn == nil, and zero extra charge on short strings below 64 KiB).
func writeStringWithCancel(sb *strings.Builder, src string, cancelFn func() error, work *int) error {
	if cancelFn == nil || len(src) == 0 {
		sb.WriteString(src)
		return nil
	}
	for off := 0; off < len(src); {
		rem := strCloneCancelChunk - *work
		if rem <= 0 {
			if err := cancelFn(); err != nil {
				return err
			}
			*work = 0
			rem = strCloneCancelChunk
		}
		end := min(off+rem, len(src))
		sb.WriteString(src[off:end])
		*work += end - off
		off = end
		if *work >= strCloneCancelChunk {
			if err := cancelFn(); err != nil {
				return err
			}
			*work = 0
		}
	}
	return nil
}

// joinStringsWithCancel concatenates parts while checking memLimit (when enabled)
// and polling execution controls every 64 KiB.
func (s *State) joinStringsWithCancel(parts ...string) (string, error) {
	var total int64
	for _, p := range parts {
		total += int64(len(p))
	}
	if s.memCtrl {
		if err := s.checkMem(stringAllocBytes(total)); err != nil {
			return "", err
		}
	}
	cancelFn := s.nativeCancelFunc()
	var sb strings.Builder
	if cancelFn == nil {
		sb.Grow(int(total))
		for _, p := range parts {
			sb.WriteString(p)
		}
		return sb.String(), nil
	}
	work := 0
	for _, p := range parts {
		if err := writeStringWithCancel(&sb, p, cancelFn, &work); err != nil {
			return "", err
		}
	}
	return sb.String(), nil
}

// writeIOStringWithCancel writes src to w in bounded 64 KiB chunks while polling cancelFn.
func writeIOStringWithCancel(w io.Writer, src string, cancelFn func() error, work *int) error {
	if cancelFn == nil || len(src) == 0 {
		_, _ = io.WriteString(w, src)
		return nil
	}
	for off := 0; off < len(src); {
		rem := strCloneCancelChunk - *work
		if rem <= 0 {
			if err := cancelFn(); err != nil {
				return err
			}
			*work = 0
			rem = strCloneCancelChunk
		}
		end := min(off+rem, len(src))
		if _, err := io.WriteString(w, src[off:end]); err != nil {
			return nil
		}
		*work += end - off
		off = end
		if *work >= strCloneCancelChunk {
			if err := cancelFn(); err != nil {
				return err
			}
			*work = 0
		}
	}
	return nil
}

// countStringWithCancel counts non-overlapping occurrences of sep in src, polling cancelFn
// every 64 KiB when scanning large strings.
func countStringWithCancel(src, sep string, cancelFn func() error) (int64, error) {
	if cancelFn == nil || sep == "" || len(src) <= strCloneCancelChunk || len(sep) > len(src) {
		return int64(strings.Count(src, sep)), nil
	}
	var cnt int64
	rem := src
	scanned := 0
	for len(rem) >= len(sep) {
		win := min(len(rem), strCloneCancelChunk+len(sep)-1)
		idx := strings.Index(rem[:win], sep)
		if idx < 0 {
			if win == len(rem) {
				break
			}
			rem = rem[strCloneCancelChunk:]
			if err := cancelFn(); err != nil {
				return 0, err
			}
			scanned = 0
			continue
		}
		cnt++
		adv := idx + len(sep)
		rem = rem[adv:]
		scanned += adv
		if scanned >= strCloneCancelChunk {
			if err := cancelFn(); err != nil {
				return 0, err
			}
			scanned = 0
		}
	}
	return cnt, nil
}

// replaceAllWithCancel behaves like strings.ReplaceAll while polling cancelFn every 64 KiB.
func replaceAllWithCancel(src, oldStr, newStr string, cancelFn func() error) (string, error) {
	if cancelFn == nil || oldStr == "" || len(oldStr) > len(src) ||
		(len(src) <= strCloneCancelChunk && len(newStr) <= strCloneCancelChunk) {
		return strings.ReplaceAll(src, oldStr, newStr), nil
	}
	var sb strings.Builder
	work := 0
	rem := src
	for len(rem) > 0 {
		if len(rem) < len(oldStr) {
			if err := writeStringWithCancel(&sb, rem, cancelFn, &work); err != nil {
				return "", err
			}
			break
		}
		win := min(len(rem), strCloneCancelChunk+len(oldStr)-1)
		idx := strings.Index(rem[:win], oldStr)
		if idx < 0 {
			if win == len(rem) {
				if err := writeStringWithCancel(&sb, rem, cancelFn, &work); err != nil {
					return "", err
				}
				break
			}
			if err := writeStringWithCancel(&sb, rem[:strCloneCancelChunk], cancelFn, &work); err != nil {
				return "", err
			}
			rem = rem[strCloneCancelChunk:]
			continue
		}
		if idx > 0 {
			if err := writeStringWithCancel(&sb, rem[:idx], cancelFn, &work); err != nil {
				return "", err
			}
		}
		if err := writeStringWithCancel(&sb, newStr, cancelFn, &work); err != nil {
			return "", err
		}
		rem = rem[idx+len(oldStr):]
	}
	return sb.String(), nil
}

// cloneStringWithCancel clones src while polling execution controls every 64 KiB
// when a context deadline or instruction budget is active.
func (s *State) cloneStringWithCancel(src string) (string, error) {
	cancelFn := s.nativeCancelFunc()
	if cancelFn == nil || len(src) <= strCloneCancelChunk {
		return strings.Clone(src), nil
	}
	var sb strings.Builder
	for off := 0; off < len(src); off += strCloneCancelChunk {
		if off > 0 {
			if err := cancelFn(); err != nil {
				return "", err
			}
		}
		end := min(off+strCloneCancelChunk, len(src))
		sb.WriteString(src[off:end])
	}
	return sb.String(), nil
}

// compareStrings compares two Lua strings lexicographically (matching Lua's l_strcmp),
// polling State execution controls every 64 KiB for long strings with shared prefixes.
func (s *State) compareStrings(a, b *LuaString) (int, error) {
	if a == b {
		return 0, nil
	}
	sa, sb := s.StringOf(a), s.StringOf(b)
	n := min(len(sa), len(sb))
	cancelFn := s.nativeCancelFunc()
	if cancelFn == nil || n <= strCmpCancelChunk {
		if sa < sb {
			return -1, nil
		}
		if sa > sb {
			return 1, nil
		}
		return 0, nil
	}
	for off := 0; off < n; off += strCmpCancelChunk {
		if off > 0 {
			if err := cancelFn(); err != nil {
				return 0, err
			}
		}
		end := min(off+strCmpCancelChunk, n)
		ca, cb := sa[off:end], sb[off:end]
		if ca != cb {
			if ca < cb {
				return -1, nil
			}
			return 1, nil
		}
	}
	if len(sa) < len(sb) {
		return -1, nil
	}
	if len(sa) > len(sb) {
		return 1, nil
	}
	return 0, nil
}

// stringsEqual compares two Lua strings for equality, polling State execution controls
// every 64 KiB when comparing distinct long strings of identical length.
func (s *State) stringsEqual(a, b *LuaString) (bool, error) {
	if a == b {
		return true, nil
	}
	if a.IsShort() && b.IsShort() {
		return false, nil
	}
	if s.strLen(a) != s.strLen(b) {
		return false, nil
	}
	if (a.IsFixed() == b.IsFixed() || s.intern.seed == s.intern.frozenSeed()) &&
		a.Hash != 0 && b.Hash != 0 && a.Hash != b.Hash {
		return false, nil
	}
	sa, sb := s.StringOf(a), s.StringOf(b)
	cancelFn := s.nativeCancelFunc()
	if cancelFn == nil || len(sa) <= strCmpCancelChunk {
		return sa == sb, nil
	}
	for off := 0; off < len(sa); off += strCmpCancelChunk {
		if off > 0 {
			if err := cancelFn(); err != nil {
				return false, err
			}
		}
		end := min(off+strCmpCancelChunk, len(sa))
		if sa[off:end] != sb[off:end] {
			return false, nil
		}
	}
	return true, nil
}

// rawEqual implements Lua 5.5 rawequal(a, b) with cooperative cancel polling on long strings.
func (s *State) rawEqual(a, b Value) (bool, error) {
	if a.IsString() && b.IsString() {
		if a == b {
			return true, nil
		}
		return s.stringsEqual(s.asString(a), s.asString(b))
	}
	return RawEqual(a, b), nil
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

// hashStringWithCancel computes the same 32-bit FNV-1a hash as hashString, polling cancelFn
// every strHashCancelChunk bytes so long string keys respect context deadlines and instruction limits.
func hashStringWithCancel(s string, seed uint32, cancelFn func() error) (uint32, error) {
	if cancelFn == nil || len(s) <= strHashCancelChunk {
		return hashString(s, seed), nil
	}
	h := uint32(2166136261) ^ seed
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
		if (i & (strHashCancelChunk - 1)) == (strHashCancelChunk - 1) {
			if err := cancelFn(); err != nil {
				return 0, err
			}
		}
	}
	if h == 0 {
		h = 1
	}
	return h, nil
}

const (
	minStrBuckets = 32
)

// tmplShared holds immutable process-wide or template-wide frozen string assets
// shared read-only across all cloned States via a single 8-byte pointer.
type tmplShared struct {
	frozenArena   *arena.Arena
	frozenBuckets []arena.ObjRef
	tms           [tmCount]*LuaString
	frozenMask    uint32
	frozenSeed    uint32
}

type stringInterner struct {
	// Pointer-bearing fields grouped first.
	shared    *tmplShared
	arena     *arena.Arena
	collector *arena.Collector
	bootArena *arena.Arena
	buckets   []arena.ObjRef // noscan []uint32; power-of-2 length

	// Pure noscan scalars below.
	nextID        uint64
	seed          uint32
	bootAll       arena.ObjRef
	nuse          int32 // count of live dynamic short strings in buckets
	bootstrapping bool
}

func (si *stringInterner) frozenArena() *arena.Arena {
	if si.shared != nil {
		return si.shared.frozenArena
	}
	return si.bootArena
}

func (si *stringInterner) frozenSeed() uint32 {
	if si.shared != nil {
		return si.shared.frozenSeed
	}
	return si.seed
}

func (si *stringInterner) tm(tag TM) *LuaString {
	return si.shared.tms[tag]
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
	shared := &tmplShared{
		frozenArena: boot,
		frozenSeed:  globalStrSeed,
	}
	si := stringInterner{
		shared:        shared,
		seed:          globalStrSeed,
		nextID:        1,
		bootstrapping: true,
		bootArena:     boot,
	}
	for i := range tmCount {
		shared.tms[i] = si.Intern(tmNames[i])
	}
	for _, msg := range fixedErrMsgs {
		si.Intern(msg)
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
	if newSize < minStrBuckets {
		newSize = minStrBuckets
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
}

// FreezeBootstrap marks all strings allocated during bootstrap as immutable fixed
// stdlib strings, precomputes hashes on all frozen long strings so strArena stays
// 100% read-only across cores, compacts the arena, and returns the immutable *tmplShared.
func (si *stringInterner) FreezeBootstrap() *tmplShared {
	if si.bootArena == nil {
		return si.shared
	}
	for ref := si.bootAll; ref != arena.NullRef; {
		ls := arena.AsFast[LuaString](si.bootArena, ref)
		ls.hdr.Flags |= strFlagFixed
		if !ls.IsShort() && ls.Hash == 0 {
			ls.Hash = hashString(ls.inlineStr(), si.seed)
		}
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
	si.bootArena.CompactSnapshot()
	shared := &tmplShared{
		frozenArena:   si.bootArena,
		frozenBuckets: si.buckets,
		frozenMask:    uint32(len(si.buckets) - 1),
		frozenSeed:    si.seed,
	}
	for i := range tmCount {
		if si.shared != nil && si.shared.tms[i] != nil {
			shared.tms[i] = arena.AsFast[LuaString](si.bootArena, si.shared.tms[i].self)
		}
	}
	si.shared = shared
	return shared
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

// checkSizesEmergency shrinks oversized short-string buckets during emergency GC so
// reclaimed short strings immediately release bucket slice memory under SetMemoryLimit.
func (si *stringInterner) checkSizesEmergency() {
	for len(si.buckets) > minStrBuckets && int(si.nuse) < len(si.buckets)/4 {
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

func (si *stringInterner) lookupFrozenShort(s string) (*LuaString, bool) {
	sh := si.shared
	if len(s) > maxShortStringLen || sh == nil || len(sh.frozenBuckets) == 0 {
		return nil, false
	}
	h := hashString(s, sh.frozenSeed)
	for ref := sh.frozenBuckets[h&sh.frozenMask]; ref != arena.NullRef; {
		ls := arena.AsSmall[LuaString](sh.frozenArena, ref)
		if ls.Hash == h && ls.Len == uint32(len(s)) && ls.inlineStr() == s {
			return ls, true
		}
		ref = ls.HNext
	}
	return nil, false
}

// LiveDynamicShort returns the number of live dynamic short strings in this State.
func (si *stringInterner) LiveDynamicShort() int {
	return int(si.nuse)
}

// Close releases per-State dynamic string table metadata (State.Close frees the Arena).
func (si *stringInterner) Close() {
	si.buckets = nil
	si.nuse = 0
	si.arena = nil
	si.collector = nil
	si.bootArena = nil
}

// hash returns the cached hash of ls in s, computing it lazily for per-State dynamic
// long strings using s.intern.seed without atomics. Immutable frozen long strings return
// their precomputed hash when s.intern.seed == frozenSeed, or compute on the fly without
// mutating frozen memory when s uses a custom seed.
func (ls *LuaString) hash(s *State) uint32 {
	if ls.IsShort() {
		return ls.Hash
	}
	if ls.IsFixed() {
		if ls.Hash != 0 && (s == nil || s.intern.seed == s.intern.frozenSeed()) {
			return ls.Hash
		}
		seed := globalStrSeed
		if s != nil {
			seed = s.intern.seed
		}
		h := hashString(ls.inlineStr(), seed)
		if s != nil && s.intern.bootstrapping {
			ls.Hash = h
		}
		return h
	}
	if ls.Hash != 0 {
		return ls.Hash
	}
	seed := globalStrSeed
	if s != nil {
		seed = s.intern.seed
	}
	h := hashString(s.StringOf(ls), seed)
	ls.Hash = h
	return h
}

func (ls *LuaString) hashWithCancel(s *State, cancelFn func() error) (uint32, error) {
	if ls.IsShort() {
		return ls.Hash, nil
	}
	if ls.IsFixed() {
		if ls.Hash != 0 && (s == nil || s.intern.seed == s.intern.frozenSeed()) {
			return ls.Hash, nil
		}
		seed := globalStrSeed
		if s != nil {
			seed = s.intern.seed
		}
		h, err := hashStringWithCancel(ls.inlineStr(), seed, cancelFn)
		if err != nil {
			return 0, err
		}
		if s != nil && s.intern.bootstrapping {
			ls.Hash = h
		}
		return h, nil
	}
	if ls.Hash != 0 {
		return ls.Hash, nil
	}
	seed := globalStrSeed
	if s != nil {
		seed = s.intern.seed
	}
	h, err := hashStringWithCancel(s.StringOf(ls), seed, cancelFn)
	if err != nil {
		return 0, err
	}
	ls.Hash = h
	return h, nil
}

func (s *State) ensureStrKeyHash(ls *LuaString) error {
	if s == nil || ls == nil || ls.IsShort() || s.strLen(ls) <= strHashCancelChunk {
		return nil
	}
	if !ls.IsFixed() && ls.Hash != 0 {
		return nil
	}
	if ls.IsFixed() && s.intern.seed == s.intern.frozenSeed() {
		return nil
	}
	cancelFn := s.nativeCancelFunc()
	if cancelFn == nil {
		return nil
	}
	_, err := ls.hashWithCancel(s, cancelFn)
	return err
}

// checkTableLongStrProbe cooperatively polls execution controls before table hash probes
// compare a huge long string against distinct same-length long strings in the probe chain.
func (s *State) checkTableLongStrProbe(t *Table, ls *LuaString) error {
	if s == nil || t == nil || t.hashRef == arena.NullRef || ls == nil || ls.IsShort() || s.strLen(ls) <= strCmpCancelChunk || !s.hasInterruptControl() {
		return nil
	}
	h := arena.AsSmall[tableHash](s.arena, t.hashRef)
	if h.nodesRef == arena.NullRef {
		return nil
	}
	nodes := h.nodesSlice(s.arena)
	mask := h.mask
	idx := ls.hash(s) & mask
	for {
		nd := &nodes[idx]
		if nd.state == nodeEmpty {
			return nil
		}
		if nd.key.IsString() {
			other := s.asString(nd.key)
			if other != ls && !other.IsShort() && s.strLen(other) == s.strLen(ls) {
				eq, err := s.stringsEqual(other, ls)
				if err != nil {
					return err
				}
				if eq && nd.state == nodeLive {
					return nil
				}
			}
		}
		idx = (idx + 1) & mask
	}
}

func (s *State) ensureLookupStrKeyHash(t *Table, ls *LuaString) error {
	if t == nil || t.hashRef == arena.NullRef {
		return nil
	}
	if err := s.ensureStrKeyHash(ls); err != nil {
		return err
	}
	return s.checkTableLongStrProbe(t, ls)
}

func (s *State) ensureLookupKeyHash(t *Table, key Value) error {
	if !key.IsString() {
		return nil
	}
	return s.ensureLookupStrKeyHash(t, s.asString(key))
}

func (s *State) ensureWriteStrKeyHash(t *Table, ls *LuaString, valNil bool) error {
	if valNil && (t == nil || t.hashRef == arena.NullRef) {
		return nil
	}
	if err := s.ensureStrKeyHash(ls); err != nil {
		return err
	}
	return s.checkTableLongStrProbe(t, ls)
}

func (si *stringInterner) lookupShortWithHash(s string) (*LuaString, uint32, bool) {
	h := hashString(s, si.seed)
	if sh := si.shared; sh != nil && len(sh.frozenBuckets) > 0 {
		hf := h
		if si.seed != sh.frozenSeed {
			hf = hashString(s, sh.frozenSeed)
		}
		for ref := sh.frozenBuckets[hf&sh.frozenMask]; ref != arena.NullRef; {
			ls := arena.AsSmall[LuaString](sh.frozenArena, ref)
			if ls.Hash == hf && ls.Len == uint32(len(s)) && ls.inlineStr() == s {
				return ls, hf, true
			}
			ref = ls.HNext
		}
	}
	a := si.activeArena()
	if len(si.buckets) > 0 && a != nil {
		mask := uint32(len(si.buckets) - 1)
		for ref := si.buckets[h&mask]; ref != arena.NullRef; {
			ls := arena.AsSmall[LuaString](a, ref)
			if ls.Hash == h && ls.Len == uint32(len(s)) && ls.inlineStr() == s {
				if !si.bootstrapping && si.collector != nil && ls.hdr.IsDead(si.collector.OtherWhite()) {
					// Resurrect dead-but-unswept short string during incremental sweep (lstring.c:internshrstr).
					ls.hdr.SetWhite(si.collector.CurrentWhite())
					ls.hdr.SetAge(arena.AgeNew)
				}
				return ls, h, true
			}
			ref = ls.HNext
		}
	}
	return nil, h, false
}

// lookupExistingShort returns an already-interned short *LuaString if present (without allocating).
func (si *stringInterner) lookupExistingShort(s string) (*LuaString, bool) {
	if len(s) > maxShortStringLen {
		return nil, false
	}
	ls, _, ok := si.lookupShortWithHash(s)
	return ls, ok
}

func (si *stringInterner) tryAllocShortWithHash(s string, h uint32) (*LuaString, error) {
	a := si.activeArena()
	total := luaStringHeaderSize + len(s)
	var (
		ref arena.ObjRef
		err error
	)
	if si.bootstrapping {
		ref, err = si.bootArena.AllocGC(total, gcKindShortStr, arena.MarkWhite0)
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
	ls.Len = uint32(len(s))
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
		si.buckets = make([]arena.ObjRef, minStrBuckets)
	} else if int(si.nuse) >= len(si.buckets) {
		si.resizeBuckets(len(si.buckets) * 2)
	}
	idx := h & uint32(len(si.buckets)-1)
	ls.HNext = si.buckets[idx]
	si.buckets[idx] = ref
	si.nuse++
	return ls, nil
}

func (si *stringInterner) allocLongString(s string) (*LuaString, error) {
	if int64(len(s)) >= math.MaxInt64-int64(luaStringHeaderSize) {
		return nil, errBlockTooBig
	}
	total := luaStringHeaderSize + len(s)
	a := si.activeArena()
	var (
		ref arena.ObjRef
		err error
	)
	if si.bootstrapping {
		ref, err = si.bootArena.AllocGC(total, gcKindLongStr, arena.MarkWhite0)
	} else {
		ref, err = si.collector.Alloc(total, gcKindLongStr)
	}
	if err != nil {
		return nil, err
	}
	ls := arena.AsFast[LuaString](a, ref)
	ls.setLongLen(len(s))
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

func (si *stringInterner) allocLongBytes(b []byte) (*LuaString, error) {
	if int64(len(b)) >= math.MaxInt64-int64(luaStringHeaderSize) {
		return nil, errBlockTooBig
	}
	total := luaStringHeaderSize + len(b)
	a := si.activeArena()
	var (
		ref arena.ObjRef
		err error
	)
	if si.bootstrapping {
		ref, err = si.bootArena.AllocGC(total, gcKindLongStr, arena.MarkWhite0)
	} else {
		ref, err = si.collector.Alloc(total, gcKindLongStr)
	}
	if err != nil {
		return nil, err
	}
	ls := arena.AsFast[LuaString](a, ref)
	ls.setLongLen(len(b))
	ls.self = ref
	if si.bootstrapping {
		ls.hdr.Flags |= strFlagFixed
		ls.hdr.Next = si.bootAll
		si.bootAll = ref
	}
	if len(b) > 0 {
		copy(a.Bytes(ref, total)[luaStringHeaderSize:], b)
	}
	return ls, nil
}

// Intern returns a canonical *LuaString for short strings (<= 40 bytes) or allocates a long string
// with lazy hashing inside the per-State noscan Arena (managed by State.collector).
func (si *stringInterner) Intern(s string) *LuaString {
	if len(s) <= maxShortStringLen {
		if ls, h, ok := si.lookupShortWithHash(s); ok {
			return ls
		} else if ls, err := si.tryAllocShortWithHash(s, h); err == nil {
			return ls
		} else if mem, ok := si.lookupFrozenShort("not enough memory"); ok {
			return mem
		} else {
			panic(err)
		}
	}
	ls, err := si.allocLongString(s)
	if err == nil {
		return ls
	}
	if mem, ok := si.lookupFrozenShort("not enough memory"); ok {
		return mem
	}
	panic(err)
}

// SetSeed updates this State's per-State string hash seed, rehashing dynamic short strings,
// invalidating cached dynamic long-string hashes, and rehashing live tables with string keys.
func (s *State) SetSeed(seed uint32) {
	if seed == 0 {
		seed = 0x9e3779b9
	}
	if s.intern.seed == seed {
		return
	}
	s.intern.seed = seed
	if s.intern.bootstrapping && s.intern.shared != nil {
		s.intern.shared.frozenSeed = seed
	}
	// Recompute dynamic short-string hashes and rebucket si.buckets.
	a := s.intern.activeArena()
	if len(s.intern.buckets) > 0 && a != nil {
		nb := make([]arena.ObjRef, len(s.intern.buckets))
		mask := uint32(len(nb) - 1)
		for _, head := range s.intern.buckets {
			for ref := head; ref != arena.NullRef; {
				ls := arena.AsSmall[LuaString](a, ref)
				next := ls.HNext
				h := hashString(ls.inlineStr(), seed)
				ls.Hash = h
				idx := h & mask
				ls.HNext = nb[idx]
				nb[idx] = ref
				ref = next
			}
		}
		s.intern.buckets = nb
	}
	// Invalidate cached dynamic long-string hashes so they recompute under the new seed.
	if s.collector != nil && s.arena != nil {
		s.collector.ForEachAllGC(func(ref arena.ObjRef) {
			hdr := s.arena.Header(ref)
			if hdr.Kind == gcKindLongStr && hdr.Flags&strFlagFixed == 0 {
				arena.AsFast[LuaString](s.arena, ref).Hash = 0
			}
		})
	}
	// Rehash live tables whose hash parts may contain string keys hashed under the old seed.
	for _, tref := range s.hashedTables {
		if tref != arena.NullRef && s.arena.IsLive(tref) && s.arena.Header(tref).Kind == gcKindTable {
			arena.AsSmall[Table](s.arena, tref).rehashForSeed(s)
		}
	}
}

// TryIntern interns or wraps str as a *LuaString after checking newly allocated string
// storage (and any short-string bucket growth) against the State's memory limit and AllocHook.
func (s *State) TryIntern(str string) (*LuaString, error) {
	if len(str) <= maxShortStringLen {
		ls, h, ok := s.intern.lookupShortWithHash(str)
		if ok {
			return ls, nil
		}
		if s.memCtrl {
			need := arenaAllocSize(int64(len(str))+int64(luaStringHeaderSize)) + s.intern.nextBucketGrowDelta()
			if s.memLimit > 0 && need > s.memLimit {
				return nil, s.memError()
			}
			// Guard against str aliasing an unrooted Arena slot that emergency GC might sweep.
			var buf [maxShortStringLen]byte
			copy(buf[:], str)
			safeStr := unsafe.String(&buf[0], len(str))
			if err := s.checkMem(need); err != nil {
				return nil, err
			}
			// Re-check in case emergency GC altered buckets or resurrected an entry.
			if ls2, h2, ok2 := s.intern.lookupShortWithHash(safeStr); ok2 {
				return ls2, nil
			} else {
				ls2, err := s.intern.tryAllocShortWithHash(safeStr, h2)
				if err != nil {
					return nil, s.memError()
				}
				return ls2, nil
			}
		}
		ls, err := s.intern.tryAllocShortWithHash(str, h)
		if err != nil {
			return nil, s.memError()
		}
		return ls, nil
	}
	if int64(len(str)) >= math.MaxInt64-int64(luaStringHeaderSize) {
		return nil, errBlockTooBig
	}
	if s.memCtrl {
		need := arenaAllocSize(int64(len(str)) + int64(luaStringHeaderSize))
		if s.memLimit > 0 && need > s.memLimit {
			return nil, s.memError()
		}
		if (s.memLimit > 0 && s.MemoryUsage()+need > s.memLimit) || (s.ext != nil && s.ext.allocHook != nil) {
			str = strings.Clone(str)
		}
		if err := s.checkMem(need); err != nil {
			return nil, err
		}
	}
	ls, err := s.intern.allocLongString(str)
	if err != nil {
		return nil, s.memError()
	}
	return ls, nil
}

// TryInternBytes interns or wraps b as a *LuaString without allocating a temporary Go string.
func (s *State) TryInternBytes(b []byte) (*LuaString, error) {
	if len(b) <= maxShortStringLen {
		var buf [maxShortStringLen]byte
		copy(buf[:], b)
		str := unsafe.String(&buf[0], len(b))
		ls, h, ok := s.intern.lookupShortWithHash(str)
		if ok {
			return ls, nil
		}
		if s.memCtrl {
			need := arenaAllocSize(int64(len(b))+int64(luaStringHeaderSize)) + s.intern.nextBucketGrowDelta()
			if s.memLimit > 0 && need > s.memLimit {
				return nil, s.memError()
			}
			if err := s.checkMem(need); err != nil {
				return nil, err
			}
			if ls2, h2, ok2 := s.intern.lookupShortWithHash(str); ok2 {
				return ls2, nil
			} else {
				ls2, err := s.intern.tryAllocShortWithHash(str, h2)
				if err != nil {
					return nil, s.memError()
				}
				return ls2, nil
			}
		}
		ls, err := s.intern.tryAllocShortWithHash(str, h)
		if err != nil {
			return nil, s.memError()
		}
		return ls, nil
	}
	if int64(len(b)) >= math.MaxInt64-int64(luaStringHeaderSize) {
		return nil, errBlockTooBig
	}
	if s.memCtrl {
		need := arenaAllocSize(int64(len(b)) + int64(luaStringHeaderSize))
		if s.memLimit > 0 && need > s.memLimit {
			return nil, s.memError()
		}
		if err := s.checkMem(need); err != nil {
			return nil, err
		}
	}
	ls, err := s.intern.allocLongBytes(b)
	if err != nil {
		return nil, s.memError()
	}
	return ls, nil
}

// TryExternalString creates a Lua external string backed by buf (matching PUC-Rio
// Lua 5.5.1 lua_pushexternalstring / lstring.c:luaS_newextlstr).
// Every external string (including 0B and <=40B) stays an external LUA_VLNGSTR
// (IsExternal() && !IsShort()) inside this State's per-State external string table;
// release (if non-nil) is invoked once on OOM, GC sweep, or State.Close().
func (s *State) TryExternalString(buf []byte, release func()) (Value, error) {
	var charged int64
	if release != nil {
		charged = int64(len(buf))
	}
	need := int64(luaStringHeaderSize) + charged
	if s.memCtrl {
		if err := s.checkMem(need); err != nil {
			if release != nil {
				release()
			}
			return NilValue(), err
		}
	}
	ref, err := s.collector.Alloc(luaStringHeaderSize, gcKindLongStr)
	if err != nil {
		if release != nil {
			release()
		}
		return NilValue(), s.memError()
	}
	ls := arena.AsSmall[LuaString](s.arena, ref)
	var str string
	if len(buf) > 0 {
		str = unsafe.String(unsafe.SliceData(buf), len(buf))
	}
	slot := s.allocExtStr(str, release, charged)
	ls.ID = uint64(slot)
	setExtStrLen(ls, len(buf))
	ls.self = ref
	ls.hdr.Flags |= strFlagExternal
	if charged > 0 {
		s.extStrBytes += charged
	}
	return StringValue(ls), nil
}

// TryExternalStringPrecharged transfers ownership of buf (len > 40) whose capacity
// (precharged bytes) is already accounted, moving it to external string accounting
// with zero release closure allocation (used by Buffer.Result).
func (s *State) TryExternalStringPrecharged(buf []byte, precharged int64) (Value, error) {
	if len(buf) <= maxShortStringLen {
		ls, err := s.TryInternBytes(buf)
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}
	if s.memCtrl {
		if err := s.checkMem(int64(luaStringHeaderSize)); err != nil {
			return NilValue(), err
		}
	}
	ref, err := s.collector.Alloc(luaStringHeaderSize, gcKindLongStr)
	if err != nil {
		return NilValue(), s.memError()
	}
	ls := arena.AsSmall[LuaString](s.arena, ref)
	str := unsafe.String(unsafe.SliceData(buf), len(buf))
	slot := s.allocExtStr(str, nil, precharged)
	ls.ID = uint64(slot)
	setExtStrLen(ls, len(buf))
	ls.self = ref
	ls.hdr.Flags |= strFlagExternal
	if precharged > 0 {
		s.extStrBytes += precharged
	}
	return StringValue(ls), nil
}

// TryExternalStringReadOnly creates a Lua external string backed by an immutable Go
// string (matching lua_pushexternalstring: stays external until GC/Close even for <=40B).
func (s *State) TryExternalStringReadOnly(str string, release func()) (Value, error) {
	var charged int64
	if release != nil {
		charged = int64(len(str))
	}
	need := int64(luaStringHeaderSize) + charged
	if s.memCtrl {
		if err := s.checkMem(need); err != nil {
			if release != nil {
				release()
			}
			return NilValue(), err
		}
	}
	ref, err := s.collector.Alloc(luaStringHeaderSize, gcKindLongStr)
	if err != nil {
		if release != nil {
			release()
		}
		return NilValue(), s.memError()
	}
	ls := arena.AsSmall[LuaString](s.arena, ref)
	slot := s.allocExtStr(str, release, charged)
	ls.ID = uint64(slot)
	setExtStrLen(ls, len(str))
	ls.self = ref
	ls.hdr.Flags |= strFlagExternal
	if charged > 0 {
		s.extStrBytes += charged
	}
	return StringValue(ls), nil
}

// normalizeShortExtKey implements Lua 5.5.1 lstring.c:luaS_normstr for a <=40B external
// string used as a table key on insert. Pins tbl, key, and val across TryIntern when
// memory controls are active so emergency GC cannot sweep live operands.
func (s *State) normalizeShortExtKey(k *LuaString, tbl, val Value) (*LuaString, error) {
	str := s.StringOf(k)
	if existing, ok := s.intern.lookupExistingShort(str); ok {
		return existing, nil
	}
	if s.memCtrl {
		mark := s.PinTempMark()
		s.PinTemp(tbl)
		s.PinTemp(StringValue(k))
		s.PinTemp(val)
		ls, err := s.TryIntern(str)
		s.UnpinTemp(mark)
		return ls, err
	}
	return s.TryIntern(str)
}

// tryBufferString creates a Lua string matching PUC-Rio lauxlib.c:luaL_pushresult:
// strings <= LUAL_BUFFERSIZE become regular Arena strings; larger strings become
// per-State external strings (adding only the 32B header to GCCount() while accounting
// full payload bytes against MemoryUsage()/SetMemoryLimit/AllocHook) and run GCStep(len).
func (s *State) tryBufferString(str string) (Value, error) {
	if len(str) <= luaLBufferSize {
		ls, err := s.TryIntern(str)
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}
	if int64(len(str)) >= math.MaxInt64-int64(luaStringHeaderSize) {
		return NilValue(), errBlockTooBig
	}
	charged := int64(len(str))
	need := int64(luaStringHeaderSize) + charged
	if s.memCtrl {
		if s.memLimit > 0 && need > s.memLimit {
			return NilValue(), s.memError()
		}
		if err := s.checkMem(need); err != nil {
			return NilValue(), err
		}
	}
	ref, err := s.collector.Alloc(luaStringHeaderSize, gcKindLongStr)
	if err != nil {
		return NilValue(), s.memError()
	}
	ls := arena.AsSmall[LuaString](s.arena, ref)
	slot := s.allocExtStr(str, nil, charged)
	ls.ID = uint64(slot)
	setExtStrLen(ls, len(str))
	ls.self = ref
	ls.hdr.Flags |= strFlagExternal
	s.extStrBytes += charged
	val := StringValue(ls)
	if !s.collector.InFinalizer() {
		mark := s.PinTempMark()
		s.PinTemp(val)
		s.collector.StepBytes(charged)
		s.UnpinTemp(mark)
		if cerr := s.collector.CancelErr(); cerr != nil {
			s.abortErr = cerr
			return NilValue(), cerr
		}
	}
	return val, nil
}

// tryBufferBytes takes ownership of freshly built byte slice b (which caller must not
// mutate afterward) and produces a luaL_Buffer result string with zero extra copy above
// LUAL_BUFFERSIZE.
func (s *State) tryBufferBytes(b []byte) (Value, error) {
	if len(b) <= luaLBufferSize {
		ls, err := s.TryInternBytes(b)
		if err != nil {
			return NilValue(), err
		}
		return StringValue(ls), nil
	}
	if cap(b) > len(b)*2 {
		b = bytes.Clone(b)
	}
	return s.tryBufferString(unsafe.String(unsafe.SliceData(b), len(b)))
}

func (s *State) allocExtStr(str string, release func(), charged int64) uint32 {
	ext := s.ensureExt()
	if len(ext.extStrs) == 0 {
		ext.extStrs = make([]extStrEntry, 1, 8) // slot 0 unused sentinel
	}
	if n := len(ext.extStrFree); n > 0 {
		slot := ext.extStrFree[n-1]
		ext.extStrFree = ext.extStrFree[:n-1]
		ext.extStrs[slot] = extStrEntry{str: str, release: release, charged: charged}
		return slot
	}
	slot := uint32(len(ext.extStrs))
	ext.extStrs = append(ext.extStrs, extStrEntry{str: str, release: release, charged: charged})
	return slot
}

func (s *State) freeExternalString(ls *LuaString) {
	if s == nil || s.ext == nil || ls == nil {
		return
	}
	slot := uint32(ls.ID)
	if slot == 0 || int(slot) >= len(s.ext.extStrs) {
		return
	}
	entry := s.ext.extStrs[slot]
	s.ext.extStrs[slot] = extStrEntry{}
	ls.ID = 0
	s.ext.extStrFree = append(s.ext.extStrFree, slot)
	if entry.charged > 0 {
		s.subExtStrBytes(entry.charged)
	}
	if entry.release != nil {
		entry.release()
	}
}
