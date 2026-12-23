package manager

import (
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	// DefaultStartupPressureProcessCap is the process-wide byte budget for
	// startup-window mocks preserved during a memory-pressure pause when no
	// container memory guard has installed a headroom-derived cap.
	DefaultStartupPressureProcessCap int64 = 16 << 20 // 16 MiB
	minStartupPressureProcessCap     int64 = 4 << 20  // 4 MiB
	maxStartupPressureProcessCap     int64 = 32 << 20 // 32 MiB
	startupPressureHeadroomDivisor   int64 = 8        // 12.5% of pause headroom

	minStartupPressurePerDestCap  int64 = 2 << 20 // 2 MiB
	maxStartupPressurePerDestCap  int64 = 8 << 20 // 8 MiB
	startupPressurePerDestDivisor int64 = 2       // at most half of process cap

	startupPressureNextStep = "raise the agent's memory limit (--memory-limit / container memory limit), " +
		"enable sampling, or reduce request concurrency so startup calls stay within the agent's " +
		"startup-pressure protection budget and below the memory guard's ceiling"
)

// startupCharge tracks the exact held-byte reservation for one startup-window
// mock admitted during a memory-pressure pause. Value-typed so carrying it on
// ownedMock or into a sendFor done closure never pins *models.Mock on heap.
type startupCharge struct {
	dest  string
	bytes int64
}

// startupPressurePool is the lock-free process-wide held-byte pool shared
// across all SyncMockManager instances (Get() and every New()), mirroring
// processHold so many apps restarting concurrently in one DaemonSet agent
// cannot multiply past the memory guard's headroom.
type startupPressurePool struct {
	// limitBytes: 0 => DefaultStartupPressureProcessCap;
	// < 0 (-1) => explicit 0 bytes (non-viable limit, hard cutoff);
	// > 0 => explicit byte cap set by memoryguard.
	limitBytes      atomic.Int64
	heldBytes       atomic.Int64
	ceilingExceeded atomic.Bool
}

var processStartupPressure startupPressurePool

func (p *startupPressurePool) effectiveLimit() int64 {
	v := p.limitBytes.Load()
	if v == 0 {
		return DefaultStartupPressureProcessCap
	}
	if v < 0 {
		return 0
	}
	return v
}

func (p *startupPressurePool) tryReserve(sz, limit int64) bool {
	if sz <= 0 {
		return true
	}
	if limit <= 0 || sz > limit {
		return false
	}
	for {
		cur := p.heldBytes.Load()
		if cur > limit-sz {
			return false
		}
		if p.heldBytes.CompareAndSwap(cur, cur+sz) {
			return true
		}
	}
}

func (p *startupPressurePool) release(sz int64) {
	if sz <= 0 {
		return
	}
	p.heldBytes.Add(-sz)
}

// StartupPressureProcessCapForHeadroom derives the process-wide startup-mock
// protection budget from memoryguard's pause headroom (effLimit - pauseThreshold).
// Returns 0 when pauseHeadroomBytes <= 0 (non-viable memory limit).
func StartupPressureProcessCapForHeadroom(pauseHeadroomBytes int64) int64 {
	if pauseHeadroomBytes <= 0 {
		return 0
	}
	capBytes := pauseHeadroomBytes / startupPressureHeadroomDivisor
	if capBytes < minStartupPressureProcessCap {
		capBytes = minStartupPressureProcessCap
	}
	if capBytes > maxStartupPressureProcessCap {
		capBytes = maxStartupPressureProcessCap
	}
	if capBytes > pauseHeadroomBytes {
		capBytes = pauseHeadroomBytes
	}
	return capBytes
}

// StartupPressurePerDestCapForProcess derives the per-destination held-byte
// cap from the active process-wide cap so a single booting pod or unresolved
// DaemonSet destination ("") cannot exhaust the pool for sibling apps.
func StartupPressurePerDestCapForProcess(processCap int64) int64 {
	if processCap <= 0 {
		return 0
	}
	capBytes := processCap / startupPressurePerDestDivisor
	if capBytes < minStartupPressurePerDestCap {
		capBytes = minStartupPressurePerDestCap
	}
	if capBytes > maxStartupPressurePerDestCap {
		capBytes = maxStartupPressurePerDestCap
	}
	if capBytes > processCap {
		capBytes = processCap
	}
	return capBytes
}

// SetStartupPressureLimit installs the process-wide byte cap for startup-window
// mocks held under memory pressure. Passing <= 0 disables startup-pressure
// admission explicitly (used when memoryguard finds the memory limit non-viable).
func SetStartupPressureLimit(limitBytes int64) {
	if limitBytes <= 0 {
		processStartupPressure.limitBytes.Store(-1)
		return
	}
	processStartupPressure.limitBytes.Store(limitBytes)
}

// ResetStartupPressureLimits restores the default process-wide startup-pressure
// cap and clears the ceiling-exceeded cutoff (called when memoryguard exits).
func ResetStartupPressureLimits() {
	processStartupPressure.limitBytes.Store(0)
	processStartupPressure.ceilingExceeded.Store(false)
}

// SetMemoryCeilingExceeded reports whether the memory guard has reached or
// crossed its safety ceiling. While true, AddMock stops admitting new protected
// startup-window mocks during memory pressure.
func SetMemoryCeilingExceeded(exceeded bool) {
	processStartupPressure.ceilingExceeded.Store(exceeded)
}

// MemoryCeilingExceeded reports the current memory-guard ceiling cutoff flag.
func MemoryCeilingExceeded() bool {
	return processStartupPressure.ceilingExceeded.Load()
}

// StartupPressureProcessLimitBytes returns the active process-wide byte cap
// for startup-window mocks held under memory pressure.
func StartupPressureProcessLimitBytes() int64 {
	return processStartupPressure.effectiveLimit()
}

// StartupPressureProcessHeldBytes returns the total bytes currently held across
// all SyncMockManager instances for pressure-protected startup mocks.
func StartupPressureProcessHeldBytes() int64 {
	return processStartupPressure.heldBytes.Load()
}

func (m *SyncMockManager) activeStartupPool() *startupPressurePool {
	if m != nil && m.startupPool != nil {
		return m.startupPool
	}
	return &processStartupPressure
}

func (m *SyncMockManager) startupDestCap(procCap int64) int64 {
	if m.startupDestCapOverride > 0 {
		if procCap > 0 && m.startupDestCapOverride > procCap {
			return procCap
		}
		return m.startupDestCapOverride
	}
	return StartupPressurePerDestCapForProcess(procCap)
}

func (m *SyncMockManager) sizeStartupMock(mock *models.Mock) int64 {
	if mock == nil {
		return 0
	}
	if fn := m.startupMockSizer; fn != nil {
		return fn(mock)
	}
	return mockSize(mock)
}

// StartupPressureHeldBytes returns the total held bytes currently charged to
// this manager for startup-window mocks admitted during memory pressure.
func (m *SyncMockManager) StartupPressureHeldBytes() int64 {
	if m == nil {
		return 0
	}
	m.startupMu.Lock()
	defer m.startupMu.Unlock()
	var total int64
	for _, b := range m.startupDestHeld {
		total += b
	}
	return total
}

// StartupPressureDestHeldBytes returns the held bytes currently charged to dest
// on this manager for startup-window mocks admitted during memory pressure.
func (m *SyncMockManager) StartupPressureDestHeldBytes(dest string) int64 {
	if m == nil {
		return 0
	}
	m.startupMu.Lock()
	defer m.startupMu.Unlock()
	return m.startupDestHeld[dest]
}

// StartupPressureDropped returns how many startup-window mocks for dest were
// dropped due to startup-pressure budget or memory-guard ceiling exhaustion in
// the current session.
func (m *SyncMockManager) StartupPressureDropped(dest string) uint64 {
	if m == nil {
		return 0
	}
	m.startupMu.Lock()
	defer m.startupMu.Unlock()
	return m.startupDroppedByDest[dest]
}

func (m *SyncMockManager) recordBufferedStartupCharge(mock *models.Mock, c startupCharge) {
	if mock == nil || c.bytes <= 0 {
		return
	}
	m.startupMu.Lock()
	if m.startupHeldByPtr == nil {
		m.startupHeldByPtr = make(map[*models.Mock]startupCharge)
	}
	m.startupHeldByPtr[mock] = c
	m.startupHeldCount.Add(1)
	m.startupMu.Unlock()
}

func (m *SyncMockManager) transferStartupCharge(mock *models.Mock) startupCharge {
	if mock == nil || m.startupHeldCount.Load() == 0 {
		return startupCharge{}
	}
	m.startupMu.Lock()
	c, ok := m.startupHeldByPtr[mock]
	if ok {
		delete(m.startupHeldByPtr, mock)
		m.startupHeldCount.Add(-1)
	}
	m.startupMu.Unlock()
	return c
}

func (m *SyncMockManager) releaseBufferedStartup(mock *models.Mock) {
	c := m.transferStartupCharge(mock)
	if c.bytes > 0 {
		m.releaseStartupCharge(c)
	}
}

func (m *SyncMockManager) releaseStartupCharge(c startupCharge) {
	if c.bytes <= 0 {
		return
	}
	m.startupMu.Lock()
	if cur, ok := m.startupDestHeld[c.dest]; ok {
		next := cur - c.bytes
		if next <= 0 {
			delete(m.startupDestHeld, c.dest)
		} else {
			m.startupDestHeld[c.dest] = next
		}
	}
	m.startupMu.Unlock()
	m.activeStartupPool().release(c.bytes)
}

func (m *SyncMockManager) clearStartupDroppedForDest(dest string) {
	m.startupMu.Lock()
	delete(m.startupDroppedByDest, dest)
	m.startupMu.Unlock()
}

func (m *SyncMockManager) clearAllStartupDropped() {
	m.startupMu.Lock()
	clear(m.startupDroppedByDest)
	m.startupMu.Unlock()
}

func (m *SyncMockManager) noteStartupPressureDrop(dest string) uint64 {
	m.startupMu.Lock()
	if m.startupDroppedByDest == nil {
		m.startupDroppedByDest = make(map[string]uint64)
	}
	m.startupDroppedByDest[dest]++
	n := m.startupDroppedByDest[dest]
	m.startupMu.Unlock()
	return n
}

// isStartupPressureEligible reports whether mock is a per-test mock that
// qualifies for startup-window pressure protection when AddMock observes a
// memory-pressure pause.
func isStartupPressureEligible(mock *models.Mock) bool {
	if mock == nil || mock.IsUndelivered() {
		return false
	}
	if mock.TestModeInfo.Lifetime != models.LifetimePerTest {
		return false
	}
	if isOpenAtStopMock(mock) || isAsyncPreserved(mock) {
		return false
	}
	return true
}

// reportStartupPressureDrop records and logs an over-budget or ceiling-cutoff
// startup-window mock drop during memory pressure. Unlike capacity drops that
// call leaveOutAfter, this NEVER opens an open-ended shared orphan span so
// post-pause test cases and sibling apps keep recording normally.
func (m *SyncMockManager) reportStartupPressureDrop(
	mock *models.Mock,
	dest string,
	reason string,
	sz int64,
	destHeld, destCap, procHeld, procCap int64,
	ceilingExceeded bool,
) {
	nDest := m.noteStartupPressureDrop(dest)
	m.pressureDropped.Add(1)
	m.nameDrop(mock, string(MockDroppedUnderPressure))

	var onDropFn func(*models.Mock)
	if p := m.onDrop.Load(); p != nil {
		onDropFn = *p
	}
	if mock != nil && !mock.IsUndelivered() {
		if onDropFn == nil {
			m.pressureDroppedCountable.Add(1)
		} else {
			onDropFn(mock)
		}
	}

	level := zapcore.DebugLevel
	if nDest == 1 || sampled(nDest) {
		level = zapcore.ErrorLevel
	}
	ce := m.dropLogger().Check(level,
		"syncMock: startup-window mock dropped under memory pressure — "+
			"this destination's startup capture may be incomplete (post-pause test cases continue recording)")
	if ce == nil {
		return
	}
	fields := append(dropFields(mock, nDest, string(MockDroppedUnderPressure)),
		zap.String("startup_drop_reason", reason),
		zap.String("destination", dest),
		zap.Int64("mock_size_bytes", sz),
		zap.Int64("dest_held_bytes", destHeld),
		zap.Int64("dest_budget_bytes", destCap),
		zap.Int64("process_held_bytes", procHeld),
		zap.Int64("process_budget_bytes", procCap),
		zap.Bool("ceiling_exceeded", ceilingExceeded),
		zap.Uint64("dest_startup_drops_so_far", nDest),
		zap.String("next_step", startupPressureNextStep),
	)
	ce.Write(fields...)
}
