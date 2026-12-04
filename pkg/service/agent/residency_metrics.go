package agent

import (
	"slices"
	"sync"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// setResidencyMetrics tracks per-set mock residency observability, fallback
// counters, and fail-safe state for one ClientMockStorage generation, emitting
// a single INFO summary when the set finishes or is superseded.
type setResidencyMetrics struct {
	mu                   sync.Mutex
	budget               proxyPkg.MockMemoryBudget
	stageDurations       []time.Duration
	retainHits           int64
	stageCalls           int64
	fallbackReplaced     int64
	fallbackInvalidated  int64
	fallbackUnfSensitive int64
	windowMisses         int64
	aboveBudgetWarned    bool
	failSafeWarned       bool
	summaryEmitted       bool
}

func newSetResidencyMetrics(b proxyPkg.MockMemoryBudget) *setResidencyMetrics {
	return &setResidencyMetrics{budget: b}
}

func (m *setResidencyMetrics) recordStage(dur time.Duration, retained bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stageCalls++
	if retained {
		m.retainHits++
	}
	if len(m.stageDurations) < 100_000 {
		m.stageDurations = append(m.stageDurations, dur)
	}
	m.mu.Unlock()
}

func (m *setResidencyMetrics) recordFallbackReplaced() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.fallbackReplaced++
	m.mu.Unlock()
}

func (m *setResidencyMetrics) recordFallbackInvalidated() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.fallbackInvalidated++
	m.mu.Unlock()
}

func (m *setResidencyMetrics) recordFallbackUnfSensitive() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.fallbackUnfSensitive++
	m.mu.Unlock()
}

func (m *setResidencyMetrics) recordWindowMiss(_ models.Kind, _ int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.windowMisses++
	m.mu.Unlock()
}

// warnAboveBudgetOnce emits one WARN per set when the unfiltered pool's
// estimated decoded bytes exceed the resolved residency budget B (Step 3 still
// retains the single BaseTime LoadAll so pass 2 never regresses vs pass 1).
func (m *setResidencyMetrics) warnAboveBudgetOnce(logger *zap.Logger, storage *ClientMockStorage) {
	if m == nil || storage == nil || storage.unfilteredDisk == nil {
		return
	}
	estDecoded := storage.unfilteredDisk.EstimatedDecodedBytes()
	indexBytes := storage.unfilteredDisk.IndexBytes()
	m.mu.Lock()
	budget := m.budget
	winBudget := budget.WindowBudgetBytes(indexBytes)
	if estDecoded <= winBudget || m.aboveBudgetWarned {
		m.mu.Unlock()
		return
	}
	m.aboveBudgetWarned = true
	m.mu.Unlock()

	if logger != nil {
		logger.Warn("unfiltered decoded mock pool exceeds residency budget; retaining single LoadAll",
			zap.Int("poolSize", storage.unfilteredDisk.Len()),
			zap.Int64("estimatedDecodedBytes", estDecoded),
			zap.Int64("indexBytes", indexBytes),
			zap.Int64("windowBudgetBytes", winBudget),
			zap.Int64("budgetBytes", budget.BudgetBytes),
			zap.String("budgetSource", budget.Source),
		)
	}
}

// checkFailSafe inspects current Go heap live bytes against GOMEMLIMIT; when
// near the limit, it shrinks optional DiskMocks caches and logs one WARN per
// set with the exact sizes.
func (m *setResidencyMetrics) checkFailSafe(logger *zap.Logger, storage *ClientMockStorage) bool {
	if m == nil || storage == nil {
		return false
	}
	heapAlloc, goMemLimit, triggered := proxyPkg.CheckGoMemLimitPressure()
	if !triggered {
		return false
	}
	if storage.diskMocks != nil {
		storage.diskMocks.ShrinkCaches()
	}
	if storage.unfilteredDisk != nil {
		storage.unfilteredDisk.ShrinkCaches()
	}
	if win := storage.getUnfilteredWindow(); win != nil {
		win.ShrinkToMinimum()
	}
	m.mu.Lock()
	alreadyWarned := m.failSafeWarned
	m.failSafeWarned = true
	budget := m.budget
	m.mu.Unlock()

	if !alreadyWarned && logger != nil {
		var indexBytes, estDecoded int64
		poolSize := len(storage.unfiltered)
		if storage.unfilteredDisk != nil {
			poolSize += storage.unfilteredDisk.Len()
			indexBytes = storage.unfilteredDisk.IndexBytes()
			estDecoded = storage.unfilteredDisk.EstimatedDecodedBytes()
		}
		logger.Warn("mock residency fail-safe triggered near GOMEMLIMIT; shrank caches to minimum",
			zap.Uint64("heapAllocBytes", heapAlloc),
			zap.Int64("goMemLimitBytes", goMemLimit),
			zap.Int64("budgetBytes", budget.BudgetBytes),
			zap.String("budgetSource", budget.Source),
			zap.Int("poolSize", poolSize),
			zap.Int64("indexBytes", indexBytes),
			zap.Int64("estimatedDecodedBytes", estDecoded),
		)
	}
	return true
}

// emitSummaryOnce logs the per-set mock residency summary once at INFO if at
// least one staging occurred on storage.
func (m *setResidencyMetrics) emitSummaryOnce(logger *zap.Logger, storage *ClientMockStorage) {
	if m == nil || storage == nil || logger == nil {
		return
	}
	m.mu.Lock()
	if m.summaryEmitted || m.stageCalls == 0 {
		m.mu.Unlock()
		return
	}
	m.summaryEmitted = true
	budget := m.budget
	stageCalls := m.stageCalls
	retainHits := m.retainHits
	fbReplaced := m.fallbackReplaced
	fbInvalidated := m.fallbackInvalidated
	fbUnfSens := m.fallbackUnfSensitive
	winMisses := m.windowMisses
	durs := append([]time.Duration(nil), m.stageDurations...)
	m.mu.Unlock()

	poolSize := len(storage.unfiltered)
	var indexBytes, windowBytes, diskLoads, loadAllCalls int64
	var indexSegmented, windowActive bool
	var winStats proxyPkg.UnfilteredWindowStats
	if storage.unfilteredDisk != nil {
		poolSize += storage.unfilteredDisk.Len()
		indexBytes = storage.unfilteredDisk.IndexBytes()
		indexSegmented = storage.unfilteredDisk.IndexSegmented()
		windowBytes = storage.unfilteredDisk.EstimatedDecodedBytes()
		diskLoads = storage.unfilteredDisk.DiskLoads()
		loadAllCalls = storage.unfilteredDisk.LoadAllCalls()
	}
	if win := storage.getUnfilteredWindow(); win != nil {
		windowActive = true
		winStats = win.Stats()
		windowBytes = winStats.PinnedBytes + winStats.ResidentEvictableBytes
		if winStats.WindowMisses > winMisses {
			winMisses = winStats.WindowMisses
		}
	}

	var hitRate float64
	if stageCalls > 0 {
		hitRate = float64(retainHits) / float64(stageCalls)
	}
	p50, p95 := stagePercentilesMs(durs)

	logger.Info("mock residency set summary",
		zap.Int("poolSize", poolSize),
		zap.Int64("budgetBytes", budget.BudgetBytes),
		zap.String("budgetSource", budget.Source),
		zap.Int64("indexBytes", indexBytes),
		zap.Bool("indexSegmented", indexSegmented),
		zap.Bool("windowActive", windowActive),
		zap.Int64("windowBytes", windowBytes),
		zap.Int64("windowPinnedBytes", winStats.PinnedBytes),
		zap.Int64("windowMetadataBytes", winStats.MetadataBytes),
		zap.Int("windowEvictedTotal", winStats.EvictedTotal),
		zap.Int64("windowEvictions", winStats.Evictions),
		zap.Int64("windowOnMissAdmissions", winStats.OnMissAdmissions),
		zap.Int64("windowMisses", winMisses),
		zap.Int64("windowFailSafeShrinks", winStats.FailSafeShrinks),
		zap.Float64("windowHitRate", hitRate),
		zap.Int64("diskLoads", diskLoads),
		zap.Float64("stagingP50Ms", p50),
		zap.Float64("stagingP95Ms", p95),
		zap.Int64("loadAllCalls", loadAllCalls),
		zap.Int64("stageCalls", stageCalls),
		zap.Int64("fallbackReplaced", fbReplaced),
		zap.Int64("fallbackInvalidated", fbInvalidated),
		zap.Int64("fallbackUnfSensitive", fbUnfSens),
	)
}

func stagePercentilesMs(durs []time.Duration) (p50, p95 float64) {
	n := len(durs)
	if n == 0 {
		return 0, 0
	}
	slices.Sort(durs)
	idx50 := (n - 1) * 50 / 100
	idx95 := (n - 1) * 95 / 100
	return float64(durs[idx50]) / float64(time.Millisecond),
		float64(durs[idx95]) / float64(time.Millisecond)
}
