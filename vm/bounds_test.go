package vm

import (
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
)

func TestPR01StringAndTableBounds(t *testing.T) {
	// 1. LuaString.Len is 64-bit (aligned to Lua 5.5 size_t on 64-bit).
	if got := unsafe.Sizeof(LuaString{}.Len); got != 8 {
		t.Fatalf("LuaString.Len size = %d, want 8", got)
	}
	if got := unsafe.Sizeof(LuaString{}); got != 40 {
		t.Fatalf("LuaString size = %d, want 40", got)
	}

	// 2. Table bounds match 64-bit PUC-Rio Lua 5.5.1 (MAXABITS=31, MAXHBITS=30).
	if maxArrBits != 31 || maxArrSize != 1<<31 {
		t.Fatalf("unexpected array bounds: bits=%d size=%d", maxArrBits, maxArrSize)
	}
	if maxHashBits != 30 || maxHashSize != 1<<30 {
		t.Fatalf("unexpected hash bounds: bits=%d size=%d", maxHashBits, maxHashSize)
	}

	// 3. tableCounters.countInt and computeSizes handle keys up to 2^31 without uint32 shift overflow.
	var ct tableCounters
	ct.countInt(1 << 29)
	ct.countInt(1 << 30)
	ct.countInt(maxArrSize)     // 2^31: must be counted in bucket 31
	ct.countInt(maxArrSize + 1) // > 2^31: must be ignored
	if ct.na != 3 {
		t.Fatalf("ct.na = %d, want 3", ct.na)
	}
	if ct.nums[29] != 1 || ct.nums[30] != 1 || ct.nums[31] != 1 {
		t.Fatalf("unexpected high-bucket counts: [29]=%d [30]=%d [31]=%d", ct.nums[29], ct.nums[30], ct.nums[31])
	}
	// Verify computeSizes reaches bucket 31 without wrapping twotoi.
	var dense tableCounters
	dense.nums[31] = 1 << 30 // >= 1/3 occupancy of 2^31
	dense.na = 1 << 30
	if opt := dense.computeSizes(); opt != maxArrSize {
		t.Fatalf("computeSizes() = %d, want %d", opt, maxArrSize)
	}

	// 4. nextPow2ArrCap scales up to maxArrSize without overflowing uint32.
	if got := nextPow2ArrCap((1 << 30) + 1); got != maxArrSize {
		t.Fatalf("nextPow2ArrCap(1<<30+1) = %d, want %d", got, maxArrSize)
	}
	if got := nextPow2ArrCap(maxArrSize); got != maxArrSize {
		t.Fatalf("nextPow2ArrCap(maxArrSize) = %d, want %d", got, maxArrSize)
	}

	// 5. hashSizeFor follows ltable.c:setnodevector (0 or 1<<ceilLog2) up to maxHashSize (2^30).
	if got := hashSizeFor(0); got != 0 {
		t.Fatalf("hashSizeFor(0) = %d, want 0", got)
	}
	if got := hashSizeFor(1); got != 1 {
		t.Fatalf("hashSizeFor(1) = %d, want 1", got)
	}
	if got := hashSizeFor((1 << 27) + 1); got != 1<<28 {
		t.Fatalf("hashSizeFor(1<<27+1) = %d, want %d", got, 1<<28)
	}
	if got := hashSizeFor(maxHashSize); got != maxHashSize {
		t.Fatalf("hashSizeFor(maxHashSize) = %d, want %d", got, maxHashSize)
	}
}

func TestPR01NoArtificial1GiBCapAndOverflowSafety(t *testing.T) {
	// Unlimited State accepts checkMem > 1 GiB (no artificial 1 GiB cap).
	s := NewTestState()
	defer s.Close()
	if err := s.checkMem((1 << 30) + 64); err != nil {
		t.Fatalf("unlimited checkMem(>1GiB) unexpectedly failed: %v", err)
	}
	if err := s.checkMem(-1); err == nil {
		t.Fatal("checkMem(-1) should fail")
	}

	// Explicit memory limit rejects > limit cleanly, including near-MaxInt64 deltas without wraparound.
	s.SetMemoryLimit(1 << 20)
	if err := s.checkMem((1 << 20) + 1); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("checkMem(>limit) = %v, want not enough memory", err)
	}
	if err := s.checkMem(math.MaxInt64); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("checkMem(MaxInt64) = %v, want not enough memory", err)
	}

	// NewTable accepts nseq/nrec above old 2^28 / 2^26 caps as valid bounds (rejected by memLimit, not "table overflow"),
	// and rejects > maxArrSize / maxHashSize with "table overflow".
	if _, err := s.NewTable((1<<28)+1, 0); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("NewTable(2^28+1, 0) under 1MiB limit = %v, want not enough memory", err)
	}
	if _, err := s.NewTable(0, (1<<26)+1); err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Fatalf("NewTable(0, 2^26+1) under 1MiB limit = %v, want not enough memory", err)
	}
	if _, err := s.NewTable(maxArrSize+1, 0); err == nil || !strings.Contains(err.Error(), "table overflow") {
		t.Fatalf("NewTable(maxArrSize+1, 0) = %v, want table overflow", err)
	}
	if _, err := s.NewTable(0, maxHashSize+1); err == nil || !strings.Contains(err.Error(), "table overflow") {
		t.Fatalf("NewTable(0, maxHashSize+1) = %v, want table overflow", err)
	}

	// allocArrBufInTx rejects multiplication overflow cleanly.
	if _, err := s.allocArrBufInTx(nil, 16, arena.MaxAllocSize/16+1); err == nil {
		t.Fatal("allocArrBufInTx overflow should fail")
	}

	// string.rep and string.pack overflow/limit checks via Lua.
	cl, err := s.LoadChunk([]byte(`
		local ok1, err1 = pcall(string.rep, "ab", math.maxinteger)
		assert(not ok1 and tostring(err1):find("resulting string too large", 1, true), tostring(err1))
		local ok2, err2 = pcall(string.rep, "ab", 1000000)
		assert(not ok2 and tostring(err2):find("not enough memory", 1, true), tostring(err2))
		local ok3, err3 = pcall(string.pack, "c9223372036854775807", "")
		assert(not ok3 and tostring(err3):find("not enough memory", 1, true), tostring(err3))
		local ok4, err4 = pcall(table.create, (1 << 28) + 1, 0)
		assert(not ok4 and tostring(err4):find("not enough memory", 1, true), tostring(err4))
		return "ok"
	`), "=pr01_bounds")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || s.StringData(s.AsString(res[0])) != "ok" {
		t.Fatalf("Call failed: res=%v err=%v", res, err)
	}
}

func TestArrayHighWaterAtMaxSize(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	tbl, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Next only needs the saved high-water mark when resuming after a deleted tail.
	// No payload is read at this boundary, so a small backing buffer suffices.
	MustNoErr(t, tbl.RawSetInt(s, 1, IntValue(1)))
	MustNoErr(t, tbl.RawSetInt(s, 1, NilValue()))
	tbl.arrCap = maxArrSize
	key, _, err := tbl.Next(s, IntValue(maxArrSize))
	if err != nil || !key.IsNil() {
		t.Fatalf("Next at deleted maximum array key: key=%v err=%v", key, err)
	}
}

func TestFullHashProbeTerminates(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	tbl, err := s.NewTable(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !tbl.setNodeVectorInTx(s, nil, 4) {
		t.Fatal("initialize hash")
	}
	h := arena.AsSmall[tableHash](s.arena, tbl.storageRef)
	for i := int64(-4); i < 0; i++ {
		if _, ok := h.insertKey(s, tbl, IntValue(i), IntValue(i)); !ok {
			t.Fatalf("insertKey(%d) failed in 4-slot hash", i)
		}
	}
	if _, found := tbl.hashFindSlot(s, IntValue(-5), false); found {
		t.Fatal("missing integer key found")
	}
	str, err := s.Intern("missing")
	if err != nil {
		t.Fatal(err)
	}
	if _, found := tbl.hashFindStrSlot(s, str); found {
		t.Fatal("missing string key found")
	}
	if _, found := tbl.hashFindSlot(s, IntValue(-5), true); found {
		t.Fatal("missing iteration key found")
	}
	// Delete a key that sits at its own main position so insertKey reuses its slot in place
	// even when no virgin key.IsNil() free slot remains.
	var reusedKey int64
	reusedSlot := -1
	for i := int64(-4); i < 0; i++ {
		mp := s.mainPosition(h, IntValue(i))
		if h.nodesSlice(s.arena)[mp].key == IntValue(i) {
			reusedKey = i
			reusedSlot = mp
			break
		}
	}
	if reusedSlot < 0 {
		t.Fatal("expected at least one key at its main position")
	}
	nodes := h.nodesSlice(s.arena)
	nodes[reusedSlot].val = NilValue()
	// Insert a new key with the same main position (key + 3 == key (mod 3)).
	replKey := reusedKey - 3
	if slot, ok := h.insertKey(s, tbl, IntValue(replKey), IntValue(5)); !ok || slot != reusedSlot {
		t.Fatalf("expected in-place main-position slot reuse at %d, got slot=%d ok=%v", reusedSlot, slot, ok)
	}
	if slot, found := tbl.hashFindSlot(s, IntValue(replKey), false); !found || nodes[slot].val != IntValue(5) {
		t.Fatal("reused slot value mismatch")
	}
}

func TestUserdataValueCountBounds(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	for _, n := range []int{-1, math.MaxInt16, 65535, 65536, math.MaxInt} {
		if _, err := s.NewUserdata(nil, n); err == nil {
			t.Fatalf("NewUserdata(nil, %d) accepted an invalid value count", n)
		}
	}
	u, err := s.NewUserdata(nil, math.MaxInt16-1)
	if err != nil {
		t.Fatalf("NewUserdata(nil, %d) failed: %v", math.MaxInt16-1, err)
	}
	if !s.SetUserdataUValue(s.asUserdata(u), math.MaxInt16-2, IntValue(42)) {
		t.Fatal("SetUserdataUValue failed on max valid slot")
	}
	if got, ok := s.UserdataUValue(s.asUserdata(u), math.MaxInt16-2); !ok || got != IntValue(42) {
		t.Fatalf("UserdataUValue on max valid slot = (%v, %v), want (42, true)", got, ok)
	}
}

func TestStringRepIntegerOverflow(t *testing.T) {
	s := NewTestState()
	defer s.Close()
	cl, err := s.LoadChunk([]byte(`
		local function too_large(value, count, separator)
			local ok, err = pcall(string.rep, value, count, separator)
			assert(not ok and tostring(err):find("resulting string too large", 1, true), tostring(err))
		end
		too_large("abcd", 1 << 62, "")
		too_large("", 1 << 62, "abcd")
		too_large("ab", (1 << 61) + 1, "ab")
		assert(string.rep("", math.maxinteger, "") == "")
		assert(string.rep("ab", 3, "-") == "ab-ab-ab")
		assert(string.rep("", 3, "-") == "--")
	`), "=string_rep_integer_overflow")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(cl); err != nil {
		t.Fatal(err)
	}
}
