package arena

import "math"

// MemoryStats reports a State's O(1) incremental memory accounting breakdown.
type MemoryStats struct {
	// Live is the byte total of currently live allocations (Arena slots/large spans
	// plus retained VM-owned external live storage).
	Live int64
	// Metadata is the byte total of Arena internal bookkeeping structures
	// (Arena page/span indices, live bitmaps, and GoRefs handle slots).
	Metadata int64
	// Reserved is the byte total currently reserved for in-flight or deferred allocations
	// that have been budgeted against the limit but not yet materialized in Live/Metadata.
	Reserved int64
	// Temporary is the byte total of short-lived transient buffers (streaming compile,
	// undump, and chunked I/O reads).
	Temporary int64
}

// Used returns currently occupied bytes (Live + Metadata + Temporary),
// excluding unmaterialized Reserved bytes.
func (m MemoryStats) Used() int64 {
	return m.Live + m.Metadata + m.Temporary
}

// LuaBytes returns Lua-visible allocated bytes (Live + Temporary), matching PUC-Rio
// gettotalbytes(g) and collectgarbage("count") * 1024 (excluding internal Arena/VM metadata).
func (m MemoryStats) LuaBytes() int64 {
	return m.Live + m.Temporary
}

// Budget returns total committed bytes checked against the memory limit
// (Live + Metadata + Reserved + Temporary).
func (m MemoryStats) Budget() int64 {
	return m.Live + m.Metadata + m.Reserved + m.Temporary
}

// EmergencyCollector is implemented by the owning VM State to run a single
// non-reentrant, finalizer-suppressing emergency GC pass on allocation pressure
// (matching third_party/lua/lmem.c:tryagain and lgc.c:luaC_fullgc(L, 1)).
type EmergencyCollector interface {
	CollectEmergency()
}

// Ledger maintains O(1) incremental memory accounting, per-State hard-limit checks,
// in-flight allocation reservations, emergency GC guards, and GC debt synchronization.
//
// Intended to be embedded as a value field on vm.State (zero extra heap allocations).
type Ledger struct {
	collector *Collector
	emGC      EmergencyCollector

	live      int64
	arenaMeta int64 // internal Arena slab/span index, live-bitmap & GoRefs metadata
	reserved  int64
	temporary int64
	extTemp   int64 // external luaL_Buffer box bytes within temporary (budgeted, non-debt)
	limit     int64 // <= 0 disables limit enforcement

	stopEm int32 // > 0 suppresses emergency GC (lstate.h: g->gcstopem)
	ready  bool  // true once the owning State is fully constructed (lstate.h: completestate)
}

// ReserveTx tracks an active in-flight reservation and optional replacement credit
// for multi-block allocations or block replacements (Realloc / table rehash / thread init).
// Always pair with defer tx.Release(ledger) so failed or short-circuited paths cancel
// any unconsumed reservation.
type ReserveTx struct {
	reserved int64
	credit   int64
	active   bool
	gcTried  bool
}

// Init resets the ledger to initial live and Arena-metadata totals (preserving bindings/limit).
func (l *Ledger) Init(live, arenaMeta int64) {
	if live < 0 {
		live = 0
	}
	if arenaMeta < 0 {
		arenaMeta = 0
	}
	l.live = live
	l.arenaMeta = arenaMeta
	l.reserved = 0
	l.temporary = 0
	l.extTemp = 0
}

// Reset zeroes all accounting counters (used on State.Close).
func (l *Ledger) Reset() {
	l.live = 0
	l.arenaMeta = 0
	l.reserved = 0
	l.temporary = 0
	l.extTemp = 0
}

// BindCollector attaches the State's GC Collector for incremental debt and threshold updates.
func (l *Ledger) BindCollector(c *Collector) {
	l.collector = c
	if c != nil {
		c.ledger = l
	}
}

// BindEmergencyGC attaches the owning State's emergency GC callback.
func (l *Ledger) BindEmergencyGC(em EmergencyCollector) { l.emGC = em }

// SetReady marks whether the owning State is fully built and eligible for emergency GC
// (matching PUC-Rio lstate.h:completestate).
func (l *Ledger) SetReady(ready bool) { l.ready = ready }

// SetLimit configures the per-State memory cap in bytes (<= 0 disables enforcement).
func (l *Ledger) SetLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	l.limit = limit
}

// Limit returns the configured memory cap (0 if unlimited).
func (l *Ledger) Limit() int64 { return l.limit }

// Used returns the exact occupied byte total (Live + Metadata + Temporary) in O(1).
func (l *Ledger) Used() int64 { return l.live + l.arenaMeta + l.temporary }

// Live returns the exact live-object byte total (Arena live + VM external live) in O(1).
func (l *Ledger) Live() int64 { return l.live }

// LuaBytes returns the O(1) Lua-visible allocated byte total (Live + Temporary).
func (l *Ledger) LuaBytes() int64 { return l.live + l.temporary }

// GCBytes returns the O(1) GC-tracked byte total (Live + GC-tracked Temporary, excluding
// external luaL_Buffer scratch boxes allocated directly via allocf per lauxlib.c:484-500).
// Matches PUC-Rio gettotalbytes(g) for collectgarbage("count") and GC threshold pacing.
func (l *Ledger) GCBytes() int64 { return l.live + l.temporary - l.extTemp }

// Stats returns the full four-category accounting snapshot in O(1).
func (l *Ledger) Stats() MemoryStats {
	return MemoryStats{
		Live:      l.live,
		Metadata:  l.arenaMeta,
		Reserved:  l.reserved,
		Temporary: l.temporary,
	}
}

// EnterStopEmergency increments the emergency-GC suppression depth (lstate.h: g->gcstopem).
func (l *Ledger) EnterStopEmergency() { l.stopEm++ }

// LeaveStopEmergency decrements the emergency-GC suppression depth.
func (l *Ledger) LeaveStopEmergency() {
	if l.stopEm > 0 {
		l.stopEm--
	}
}

// CanEmergencyGC reports whether an emergency collection may run right now
// (matching third_party/lua/lmem.c:cantryagain and lgc.c:luaC_fullgc).
func (l *Ledger) CanEmergencyGC() bool {
	if !l.ready || l.stopEm > 0 || l.emGC == nil || l.collector == nil {
		return false
	}
	return !l.collector.InGC() && !l.collector.IsEmergency() && !l.collector.IsClosing()
}

// CanFit reports in O(1) whether adding delta bytes stays within l.limit
// without triggering GC or mutating state.
func (l *Ledger) CanFit(delta int64) bool {
	if delta <= 0 {
		return true
	}
	budget := l.Used() + l.reserved
	if l.limit <= 0 {
		return budget <= math.MaxInt64-delta
	}
	return delta <= l.limit && budget <= l.limit-delta
}

// CanFitRealloc reports in O(1) whether a replacement/reallocation with signed netDelta
// fits within l.limit without triggering emergency GC. Shared between VM root-pinning
// pre-checks and Arena.Realloc so both agree identically on zero-net over-limit replacements:
//   - netDelta < 0 (strict shrink): always fits without GC.
//   - netDelta == 0: fits unless current budget already exceeds a lowered limit.
//   - netDelta > 0: fits iff CanFit(netDelta).
func (l *Ledger) CanFitRealloc(netDelta int64) bool {
	return l.canFitReallocAt(l.Used()+l.reserved, netDelta)
}

func (l *Ledger) canFitReallocAt(budget, netDelta int64) bool {
	if netDelta < 0 {
		return true
	}
	if l.limit <= 0 {
		return netDelta == 0 || budget <= math.MaxInt64-netDelta
	}
	if netDelta == 0 {
		return budget <= l.limit
	}
	return netDelta <= l.limit && budget <= l.limit-netDelta
}

// CanFitTwoStep reports in O(1) whether an optional step-1 replacement (net delta s1Net)
// followed by an optional step-2 reallocation (net delta s2Net) each pass CanFitRealloc
// against the evolving budget without triggering emergency GC.
func (l *Ledger) CanFitTwoStep(hasStep1 bool, s1Net int64, hasStep2 bool, s2Net int64) bool {
	budget := l.Used() + l.reserved
	if hasStep1 {
		if !l.canFitReallocAt(budget, s1Net) {
			return false
		}
		budget = max(budget+s1Net, 0)
	}
	if hasStep2 {
		return l.canFitReallocAt(budget, s2Net)
	}
	return true
}

// TryEmergencyGC runs at most one emergency GC cycle if allowed by CanEmergencyGC.
// Returns true iff an emergency GC actually ran.
func (l *Ledger) TryEmergencyGC() bool {
	if !l.CanEmergencyGC() {
		return false
	}
	return l.RunEmergencyGC(l.emGC.CollectEmergency)
}

// RunEmergencyGC invokes fn under emergency-GC reentrancy suppression if allowed.
// fn does not escape.
func (l *Ledger) RunEmergencyGC(fn func()) bool {
	if !l.CanEmergencyGC() || fn == nil {
		return false
	}
	l.stopEm++
	fn()
	l.stopEm--
	return true
}

// Check verifies that delta additional bytes fit within the memory limit,
// running at most one emergency GC cycle on pressure if permitted.
func (l *Ledger) Check(delta int64) bool {
	if delta < 0 {
		return false
	}
	if l.CanFit(delta) {
		return true
	}
	if !l.TryEmergencyGC() {
		return false
	}
	return l.CanFit(delta)
}

// BeginReserveNoGC reserves need bytes without invoking emergency GC and records
// optional credit bytes for old blocks that will be freed on commit.
// Callers must always pair a successful reservation with defer tx.Release(l).
func (l *Ledger) BeginReserveNoGC(need, credit int64) (ReserveTx, bool) {
	if need < 0 {
		need = 0
	}
	if credit < 0 {
		credit = 0
	}
	if need > 0 {
		if !l.CanFit(need) {
			return ReserveTx{}, false
		}
		l.reserved += need
	}
	return ReserveTx{reserved: need, credit: credit, active: true}, true
}

// Release cancels any remaining unconsumed reservation in tx. Safe to call multiple times.
func (tx *ReserveTx) Release(l *Ledger) {
	if !tx.active {
		return
	}
	if tx.reserved > 0 && l != nil {
		if l.reserved >= tx.reserved {
			l.reserved -= tx.reserved
		} else {
			l.reserved = 0
		}
	}
	tx.reserved = 0
	tx.credit = 0
	tx.active = false
	tx.gcTried = false
}

// Active reports whether tx is an active ledger reservation transaction.
func (tx *ReserveTx) Active() bool { return tx.active }

// GCTried reports whether an emergency GC retry has already been attempted for tx.
func (tx *ReserveTx) GCTried() bool { return tx.gcTried }

// MarkGCTried records that an emergency GC pass was attempted for this transaction.
func (tx *ReserveTx) MarkGCTried() { tx.gcTried = true }

// reserveForAlloc attempts to reserve totalDelta bytes (without GC retry; caller handles retry).
func (l *Ledger) reserveNoGC(totalDelta int64) bool {
	if totalDelta <= 0 {
		return true
	}
	if !l.CanFit(totalDelta) {
		return false
	}
	l.reserved += totalDelta
	return true
}

// commitReserved converts reservedBytes into committed (liveDelta, metaDelta) and updates GC debt.
func (l *Ledger) commitReserved(reservedBytes, liveDelta, metaDelta int64) {
	if reservedBytes > 0 {
		if l.reserved >= reservedBytes {
			l.reserved -= reservedBytes
		} else {
			l.reserved = 0
		}
	}
	l.applyDelta(liveDelta, metaDelta, true)
}

// cancelReserved rolls back reservedBytes on allocation failure.
func (l *Ledger) cancelReserved(reservedBytes int64) {
	if reservedBytes <= 0 {
		return
	}
	if l.reserved >= reservedBytes {
		l.reserved -= reservedBytes
	} else {
		l.reserved = 0
	}
}

// consumeTxCovered deducts delta from tx.reserved first, then tx.credit, and reduces
// l.reserved by the consumed reservation amount.
func (l *Ledger) consumeTxCovered(tx *ReserveTx, delta int64) int64 {
	var fromRes int64
	if tx.reserved > 0 {
		fromRes = min(tx.reserved, delta)
		tx.reserved -= fromRes
		if l.reserved >= fromRes {
			l.reserved -= fromRes
		} else {
			l.reserved = 0
		}
	}
	if rem := delta - fromRes; rem > 0 && tx.credit > 0 {
		tx.credit -= min(tx.credit, rem)
	}
	return fromRes
}

// consumeTxForAlloc checks and consumes totalDelta from tx (and checks any overflow against l.limit),
// returning how many bytes were drawn from tx.reserved and how many from tx.credit/extra.
func (l *Ledger) consumeTxForAlloc(tx *ReserveTx, totalDelta int64) (fromRes int64, fromExtra int64, ok bool) {
	if totalDelta <= 0 {
		return 0, 0, true
	}
	avail := tx.reserved + tx.credit
	if totalDelta > avail {
		extra := totalDelta - avail
		if !l.CanFit(extra) {
			return 0, 0, false
		}
		fromExtra = extra
	}
	fromRes = l.consumeTxCovered(tx, totalDelta)
	if fromExtra > 0 {
		l.reserved += fromExtra
	}
	return fromRes, fromExtra, true
}

// CommitTxDelta consumes delta from an active tx (checking any overflow against l.limit)
// and commits it to live accounting. Used for non-Arena components inside a compound ReserveTx
// (such as protoGoBytes).
func (l *Ledger) CommitTxDelta(tx *ReserveTx, delta int64, adjustDebt bool) bool {
	_, fromExtra, ok := l.consumeTxForAlloc(tx, delta)
	if !ok {
		return false
	}
	l.cancelReserved(fromExtra)
	l.AdjustLive(delta, adjustDebt)
	return true
}

// CommitTxMetadata consumes delta from an active tx (checking any overflow against l.limit)
// and commits it to VM/Arena metadata accounting without advancing GC debt.
func (l *Ledger) CommitTxMetadata(tx *ReserveTx, delta int64) bool {
	if delta <= 0 {
		l.AdjustMetadata(delta)
		return true
	}
	_, fromExtra, ok := l.consumeTxForAlloc(tx, delta)
	if !ok {
		return false
	}
	l.cancelReserved(fromExtra)
	l.AdjustMetadata(delta)
	return true
}

func (l *Ledger) addLiveFast(delta int64) {
	l.live += delta
	if c := l.collector; c != nil {
		c.AddDebt(delta)
	}
}

func (l *Ledger) adjustLiveFast(delta int64) {
	if delta >= 0 || -delta <= l.live {
		l.live += delta
	} else {
		l.live = 0
	}
	if c := l.collector; c != nil {
		c.AdjustDebt(delta)
	}
}

func (l *Ledger) subLiveFast(freed int64) {
	if freed <= l.live {
		l.live -= freed
	} else {
		l.live = 0
	}
	if c := l.collector; c != nil {
		c.AdjustDebt(-freed)
	}
}

// applyDelta records an Arena (live, arenaMeta) delta. Only liveDelta advances GC debt so
// Collector debt changes stay 1:1 with GCBytes() (matching PUC-Rio gettotalbytes(g)).
func (l *Ledger) applyDelta(liveDelta, arenaMetaDelta int64, adjustDebt bool) {
	l.live += liveDelta
	if l.live < 0 {
		l.live = 0
	}
	l.arenaMeta += arenaMetaDelta
	if l.arenaMeta < 0 {
		l.arenaMeta = 0
	}
	if adjustDebt && l.collector != nil && liveDelta != 0 {
		l.collector.AdjustDebt(liveDelta)
	}
}

// AdjustLive records a direct external live-byte delta (e.g. boundProto Go metadata
// or open file buffers) and optionally adjusts GC debt.
func (l *Ledger) AdjustLive(delta int64, adjustDebt bool) {
	if delta >= 0 || -delta <= l.live {
		l.live += delta
	} else {
		l.live = 0
	}
	if adjustDebt && l.collector != nil {
		l.collector.AdjustDebt(delta)
	}
}

// AdjustMetadata records a direct VM metadata byte delta (without advancing GC debt,
// matching applyDelta so Collector debt tracks GCBytes 1:1).
func (l *Ledger) AdjustMetadata(delta int64) {
	if delta != 0 {
		l.applyDelta(0, delta, false)
	}
}

// AddTemporary adds delta bytes to Temporary after checking the memory limit
// (running at most one emergency GC on pressure). Returns false on OOM.
func (l *Ledger) AddTemporary(delta int64) bool {
	if delta <= 0 {
		return true
	}
	if !l.Check(delta) {
		return false
	}
	l.AddTemporaryUnchecked(delta)
	return true
}

// AddTemporaryUnchecked records delta bytes in Temporary without re-running Check.
// Callers must have already verified capacity (e.g. via rooted checkMemWithRoots or ReserveTx).
func (l *Ledger) AddTemporaryUnchecked(delta int64) {
	if delta <= 0 {
		return
	}
	l.temporary += delta
	if l.collector != nil {
		l.collector.AdjustDebt(delta)
	}
}

// AddExternalTemporaryUnchecked records external luaL_Buffer box bytes in Temporary
// and Used (for host Budget/MemoryLimit enforcement) without advancing Collector GC debt
// (matching PUC-Rio lauxlib.c:484-500 resizebox calling allocf directly).
func (l *Ledger) AddExternalTemporaryUnchecked(delta int64) {
	if delta <= 0 {
		return
	}
	l.temporary += delta
	l.extTemp += delta
}

// SubExternalTemporary releases external luaL_Buffer box bytes without touching GC debt.
func (l *Ledger) SubExternalTemporary(delta int64) {
	if delta <= 0 {
		return
	}
	released := delta
	if released > l.extTemp {
		released = l.extTemp
	}
	l.extTemp -= released
	if l.temporary >= released {
		l.temporary -= released
	} else {
		l.temporary = 0
	}
}

// SubTemporary releases delta bytes from Temporary.
func (l *Ledger) SubTemporary(delta int64) {
	if delta <= 0 {
		return
	}
	released := delta
	if l.temporary >= delta {
		l.temporary -= delta
	} else {
		released = l.temporary
		l.temporary = 0
	}
	if l.collector != nil && released > 0 {
		l.collector.AdjustDebt(-released)
	}
}
