package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	// defaultDiskStoreMemCapBytes caps DiskMocks' in-memory encoded record cache
	// (matching DiskMocks' default residentBudgetBytes) when no container memory
	// budget scales it lower.
	defaultDiskStoreMemCapBytes int64 = 64 << 20
	minDiskStoreMemCapBytes     int64 = 4 << 20

	// batchSpillThresholdBytes bounds how much spillable HTTP/Mongo response
	// payload StoreMocksBatch keeps in RAM across a single batch decode before
	// streaming subsequent large responses to a temporary rollback-safe spill
	// file (protecting the agent even if an older sender packs many multi-MB
	// mocks into one batch).
	batchSpillThresholdBytes int64 = 8 << 20
	batchSpillMinRespBytes   int   = 8 * 1024
)

// hardResidentBudgetBytes returns the enforced HTTP 507 resident-mock ceiling
// derived monotonically from real memory limits (see
// MockMemoryBudget.HardResidentBudgetBytes).
func hardResidentBudgetBytes(resBudget proxyPkg.MockMemoryBudget) int64 {
	return resBudget.HardResidentBudgetBytes()
}

func diskStoreMemBudgetBytes(resBudget proxyPkg.MockMemoryBudget) int64 {
	capBytes := defaultDiskStoreMemCapBytes
	if resBudget.BudgetBytes > 0 {
		if scaled := resBudget.BudgetBytes / 8; scaled < capBytes {
			capBytes = scaled
		}
	}
	if capBytes < minDiskStoreMemCapBytes {
		capBytes = minDiskStoreMemCapBytes
	}
	return capBytes
}

type batchSpillEntry struct {
	off int64
	n   int64
}

type batchSpilledPayload struct {
	HTTP  *models.HTTPResp
	Mongo []models.MongoResponse
}

type batchResponseSpiller struct {
	f        *os.File
	path     string
	offset   int64
	disabled bool
}

// Package-level test hooks for StoreMocksBatch response spilling, guarded by
// batchSpillHooksMu so tests stay race-free under -race without adding
// test-only fields to the production Agent struct.
var (
	batchSpillHooksMu      sync.RWMutex
	testOnBatchSpill       func(idx int, m *models.Mock, spiller *batchResponseSpiller)
	testBeforeBatchRestore func(idx int, spiller *batchResponseSpiller)
)

func (s *batchResponseSpiller) closeAndRemove() {
	if s == nil {
		return
	}
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}
	if s.path != "" {
		_ = os.Remove(s.path)
		s.path = ""
	}
}

func (s *batchResponseSpiller) spill(m *models.Mock) (batchSpillEntry, error) {
	if s.disabled {
		return batchSpillEntry{}, errors.New("batch response spiller disabled")
	}
	if s.f == nil {
		f, err := proxyPkg.CreateRealDiskTempFile("keploy-batch-spill-*.gob")
		if err != nil {
			s.disabled = true
			return batchSpillEntry{}, err
		}
		path := f.Name()
		if os.Remove(path) == nil {
			path = ""
		}
		s.f = f
		s.path = path
	}
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	payload := batchSpilledPayload{
		HTTP:  m.Spec.HTTPResp,
		Mongo: m.Spec.MongoResponses,
	}
	if err := enc.Encode(&payload); err != nil {
		s.disabled = true
		return batchSpillEntry{}, err
	}
	off := s.offset
	n, err := s.f.Write(buf.Bytes())
	if err != nil {
		s.disabled = true
		return batchSpillEntry{}, err
	}
	s.offset += int64(n)
	// Clear response payloads only after CreateTemp, Encode, and Write all
	// succeed so any error leaves m intact in memory for fail-open ingest.
	m.Spec.HTTPResp = nil
	m.Spec.MongoResponses = nil
	return batchSpillEntry{off: off, n: int64(n)}, nil
}

func (s *batchResponseSpiller) restore(m *models.Mock, e batchSpillEntry) error {
	if s == nil || s.f == nil || e.n <= 0 {
		return nil
	}
	sr := io.NewSectionReader(s.f, e.off, e.n)
	var payload batchSpilledPayload
	if err := gob.NewDecoder(sr).Decode(&payload); err != nil {
		return err
	}
	m.Spec.HTTPResp = payload.HTTP
	m.Spec.MongoResponses = payload.Mongo
	return nil
}

func spillableResponseSize(m *models.Mock) int {
	if m == nil {
		return 0
	}
	switch m.Kind {
	case models.HTTP:
		return models.HTTPResponsePayloadBytes(m.Spec.HTTPResp)
	case models.Mongo:
		n := 0
		for i := range m.Spec.MongoResponses {
			switch v := m.Spec.MongoResponses[i].Message.(type) {
			case *models.MongoOpMessage:
				if v != nil {
					for _, sec := range v.Sections {
						n += len(sec)
					}
				}
			case models.MongoOpMessage:
				for _, sec := range v.Sections {
					n += len(sec)
				}
			case *models.MongoOpReply:
				if v != nil {
					for _, doc := range v.Documents {
						n += len(doc)
					}
				}
			case models.MongoOpReply:
				for _, doc := range v.Documents {
					n += len(doc)
				}
			case *models.MongoOpCompressed:
				if v != nil {
					n += len(v.CompressedData)
				}
			case models.MongoOpCompressed:
				n += len(v.CompressedData)
			case *models.MongoOpUnknown:
				if v != nil {
					n += len(v.Data)
				}
			case models.MongoOpUnknown:
				n += len(v.Data)
			}
		}
		return n
	}
	return 0
}

// defaultStoreMocksStageTTL bounds how long an idle staged upload session is
// retained before its temporary DiskMocks file is automatically closed and
// removed.
const defaultStoreMocksStageTTL = 10 * time.Minute

var (
	// ErrStoreMocksStageNotFound reports a batch or commit referencing an
	// unknown, expired, superseded, or aborted staging session.
	ErrStoreMocksStageNotFound = errors.New("storemocks: staging session not found")

	// ErrStoreMocksIncomplete reports a commit before all declared mocks have
	// been ingested.
	ErrStoreMocksIncomplete = errors.New("storemocks: staging upload incomplete")

	// ErrStoreMocksSpillBudgetExceeded reports that resident mocks (including
	// non-spillable protocol kinds, large resident request payloads, or
	// unspilled fallback mocks when on-disk spilling fails) exceed the agent's
	// mock memory budget.
	ErrStoreMocksSpillBudgetExceeded = errors.New("storemocks: resident mocks exceed memory budget")
)

// StoreMocksSeqConflictError reports an out-of-order batch sequence number
// (seq > expectedSeq).
type StoreMocksSeqConflictError struct {
	ExpectedSeq int
	GotSeq      int
}

func (e *StoreMocksSeqConflictError) Error() string {
	return fmt.Sprintf("storemocks: out-of-order batch seq %d (expected %d)", e.GotSeq, e.ExpectedSeq)
}

type mockIngestState struct {
	storage                     *ClientMockStorage
	disk                        *proxyPkg.DiskMocks
	unfilteredDisk              *proxyPkg.DiskMocks
	strictDisk                  bool
	inPlaceSpillActive          bool
	diskInitAttempted           bool
	diskInitErr                 error
	unfilteredDiskInitErr       error
	spillFailed                 bool
	spillErr                    error
	resBudget                   proxyPkg.MockMemoryBudget
	resBudgetBytes              int64
	residentBytes               int64
	laxResidentRespBytes        int64
	laxOverflowBytes            int64
	pendingSpillBefore          map[*models.Mock]int64
	filteredDiskWriteFailures   int
	filteredDiskWriteLastErr    error
	unfilteredDiskWriteFailures int
	unfilteredDiskWriteLastErr  error
}

// logDiskWriteFailureSummary emits a single summary warning at the end of a
// mock load whenever more than one per-mock disk write failed (e.g. when the
// disk free-space floor was reached mid-load), avoiding per-recording log spam.
func (st *mockIngestState) logDiskWriteFailureSummary(logger *zap.Logger) {
	if st == nil || logger == nil {
		return
	}
	total := st.filteredDiskWriteFailures + st.unfilteredDiskWriteFailures
	if total <= 1 {
		return
	}
	logger.Warn("on-disk mock writes skipped during load; kept mocks resident",
		zap.Int("totalSkipped", total),
		zap.Int("filteredSkipped", st.filteredDiskWriteFailures),
		zap.Int("unfilteredSkipped", st.unfilteredDiskWriteFailures),
		zap.Error(firstNonNilErr(st.filteredDiskWriteLastErr, st.unfilteredDiskWriteLastErr)))
}

type storeMocksStage struct {
	mockIngestState
	id         string
	header     models.MockStreamHeader
	total      int
	asyncMocks []*models.Mock
	wantAsync  bool
	proven     bool
	tally      containerkey.RecordedTally

	mu         sync.Mutex
	nextSeq    int
	ingested   int
	closed     bool
	committing bool
	commitDone chan struct{}
	commitErr  error
	timer      *time.Timer
}

// closeLocked tears down the stage's on-disk stores and expiry timer. Caller
// holds s.mu. While a commit is in flight, ownership of s.disk and
// s.unfilteredDisk belongs to CommitStoreMocks so closeLocked leaves them to
// finish cleanly.
func (s *storeMocksStage) closeLocked() {
	if s.closed {
		return
	}
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if !s.committing {
		if s.disk != nil {
			_ = s.disk.Close()
			s.disk = nil
		}
		if s.unfilteredDisk != nil {
			_ = s.unfilteredDisk.Close()
			s.unfilteredDisk = nil
		}
	}
}

func (a *Agent) stageTTL() time.Duration {
	if a.stagingTTL > 0 {
		return a.stagingTTL
	}
	return defaultStoreMocksStageTTL
}

// BeginStoreMocks opens a staged batched upload session, superseding and
// cleaning up any prior active staging session so abandoned uploads never leak
// temporary DiskMocks files or file descriptors.
func (a *Agent) BeginStoreMocks(_ context.Context, req models.StoreMocksBeginReq) (string, error) {
	total := req.FilteredCount + req.UnfilteredCount
	if req.FilteredCount < 0 || req.UnfilteredCount < 0 || total < 0 {
		return "", fmt.Errorf("storemocks begin: invalid counts (filtered=%d unfiltered=%d)", req.FilteredCount, req.UnfilteredCount)
	}
	if uint64(total) > math.MaxUint32 {
		return "", fmt.Errorf("storemocks begin: a set of %d mocks: a mock's place in the set counts at most %d", total, uint64(math.MaxUint32))
	}

	resBudget := proxyPkg.ResolveMockMemoryBudget(a.logger)
	strictDisk := pkg.IsStrictMockWindow(a.config != nil && a.config.Test.StrictMockWindow) || a.stagesMockReplay()
	var disk *proxyPkg.DiskMocks
	var diskInitErr error
	diskInitAttempted := false
	if strictDisk {
		diskInitAttempted = true
		d, diskErr := proxyPkg.NewDiskMocksWithBudget(a.logger, diskStoreMemBudgetBytes(resBudget))
		if diskErr != nil {
			diskInitErr = diskErr
			a.logger.Warn("on-disk mock store unavailable; keeping per-test mocks resident", zap.Error(diskErr))
		} else {
			d.SetIndexBudget(resBudget.IndexBudgetBytes)
			if capBytes := resBudget.BudgetBytes / 4; capBytes > 0 && capBytes < (128<<20) {
				d.SetStartupCacheBudget(capBytes)
			}
			if resBudget.Bounded && resBudget.ContainerBytes > 0 {
				d.SetPageCacheContainerLimit(resBudget.ContainerBytes)
			}
			disk = d
		}
	}
	var unfilteredDisk *proxyPkg.DiskMocks
	var unfilteredDiskInitErr error
	if req.UnfilteredCount > 0 && (disk != nil || diskInitErr != nil || req.UnfilteredCount > unfilteredResidentLimit || int64(req.UnfilteredCount)*3072 > resBudget.BudgetBytes) {
		unfMemCap := int64(unfilteredDiskBudgetBytes)
		if scaled := resBudget.BudgetBytes / 16; scaled > 0 && scaled < unfMemCap {
			unfMemCap = scaled
		}
		ud, udErr := proxyPkg.NewDiskMocksWithBudget(a.logger, unfMemCap)
		if udErr != nil {
			unfilteredDiskInitErr = udErr
			a.logger.Warn("on-disk unfiltered mock store unavailable; keeping unfiltered mocks resident", zap.Error(udErr))
		} else {
			ud.SetIndexBudget(resBudget.IndexBudgetBytes)
			ud.SetSortByReqTime()
			ud.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			if resBudget.Bounded && resBudget.ContainerBytes > 0 {
				ud.SetPageCacheContainerLimit(resBudget.ContainerBytes)
			}
			unfilteredDisk = ud
		}
	}
	storage := &ClientMockStorage{
		diskMocks:      disk,
		unfilteredDisk: unfilteredDisk,
		metrics:        newSetResidencyMetrics(resBudget),
	}
	if disk == nil {
		storage.filtered = make([]*models.Mock, 0, presizeCap(req.FilteredCount))
	}
	if unfilteredDisk == nil {
		storage.unfiltered = make([]*models.Mock, 0, presizeCap(req.UnfilteredCount))
	}
	proven := provenswitch.ExactMatching()
	if proven {
		storage.dests = recordedDests{}
	}

	id := rand.Text()
	st := &storeMocksStage{
		id:     id,
		header: models.MockStreamHeader{FilteredCount: req.FilteredCount, UnfilteredCount: req.UnfilteredCount},
		total:  total,
		mockIngestState: mockIngestState{
			storage:               storage,
			disk:                  disk,
			unfilteredDisk:        unfilteredDisk,
			strictDisk:            strictDisk,
			diskInitAttempted:     diskInitAttempted,
			diskInitErr:           diskInitErr,
			unfilteredDiskInitErr: unfilteredDiskInitErr,
			resBudget:             resBudget,
			resBudgetBytes:        hardResidentBudgetBytes(resBudget),
		},
		wantAsync: a.wantsAsyncMocks(),
		proven:    proven,
	}

	ttl := a.stageTTL()
	var superseded []*storeMocksStage
	a.stagingMu.Lock()
	for oldID, oldSt := range a.staging {
		superseded = append(superseded, oldSt)
		delete(a.staging, oldID)
	}
	if a.staging == nil {
		a.staging = make(map[string]*storeMocksStage)
	}
	st.timer = time.AfterFunc(ttl, func() {
		a.expireStoreMocksStage(id, st)
	})
	a.staging[id] = st
	a.stagingMu.Unlock()

	for _, oldSt := range superseded {
		oldSt.mu.Lock()
		oldSt.closeLocked()
		oldSt.mu.Unlock()
	}

	return id, nil
}

func (a *Agent) expireStoreMocksStage(id string, st *storeMocksStage) {
	a.stagingMu.Lock()
	cur, ok := a.staging[id]
	if ok && cur == st {
		delete(a.staging, id)
	}
	a.stagingMu.Unlock()

	st.mu.Lock()
	st.closeLocked()
	st.mu.Unlock()
}

func (a *Agent) lookupStage(stagingID string) (*storeMocksStage, bool) {
	if stagingID == "" {
		return nil, false
	}
	a.stagingMu.Lock()
	st, ok := a.staging[stagingID]
	a.stagingMu.Unlock()
	return st, ok
}

func approxResidentMockBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	payload := models.EstimateMockPayloadBytes(m)
	if payload > math.MaxInt64-1024 {
		return math.MaxInt64
	}
	return 1024 + payload
}

func (a *Agent) shouldLazySpillLax(spillingActive bool, respBytes *int64, residentBytes int64, triggerBytes int64, m *models.Mock) bool {
	if spillingActive {
		return true
	}
	*respBytes += int64(spillableResponseSize(m))
	if triggerBytes <= 0 {
		return false
	}
	return *respBytes > triggerBytes || residentBytes+approxResidentMockBytes(m) > triggerBytes
}

func (a *Agent) ensureSpillDisk(disk **proxyPkg.DiskMocks, storage *ClientMockStorage, attempted *bool, initErr *error, resBudget proxyPkg.MockMemoryBudget) (*proxyPkg.DiskMocks, bool) {
	if *disk != nil || *attempted {
		return *disk, false
	}
	*attempted = true
	d, err := proxyPkg.NewDiskMocksWithBudget(a.logger, diskStoreMemBudgetBytes(resBudget))
	if err != nil {
		*initErr = err
		a.logger.Warn("on-disk mock response spill store unavailable; keeping mock responses resident", zap.Error(err))
		return nil, false
	}
	d.SetIndexBudget(resBudget.IndexBudgetBytes)
	if capBytes := resBudget.BudgetBytes / 4; capBytes > 0 && capBytes < (128<<20) {
		d.SetStartupCacheBudget(capBytes)
	}
	if resBudget.Bounded && resBudget.ContainerBytes > 0 {
		d.SetPageCacheContainerLimit(resBudget.ContainerBytes)
	}
	*disk = d
	if storage != nil {
		storage.diskMocks = d
	}
	return d, true
}

func firstNonNilErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// checkResidentMockBudget accounts for m's current resident memory footprint
// (after any DiskMocks.SpillResponseInPlace has cleared spilled response
// payloads) and enforces residentBytes <= *budgetBytes across all protocols,
// modes, and disk health states whenever a real container memory limit is in
// force (*budgetBytes > 0). Right before refusing, it re-reads the live
// container memory limit and updates *budgetBytes in place so an in-place
// limit raise or removal is honoured without repeated procfs reads.
func checkResidentMockBudget(residentBytes *int64, budgetBytes *int64, initialCgroupBytes int64, m *models.Mock, spillCause error) error {
	added := approxResidentMockBytes(m)
	if *residentBytes > math.MaxInt64-added {
		*residentBytes = math.MaxInt64
	} else {
		*residentBytes += added
	}
	if budgetBytes == nil || *budgetBytes <= 0 || *residentBytes <= *budgetBytes {
		return nil
	}
	fresh, ok := proxyPkg.ReadCurrentHardResidentLimit(initialCgroupBytes)
	if !ok {
		*budgetBytes = 0
		return nil
	}
	if fresh > *budgetBytes {
		*budgetBytes = fresh
		if *residentBytes <= *budgetBytes {
			return nil
		}
	}
	if spillCause != nil {
		return fmt.Errorf("%w (on-disk mock spill failed; resident=%d bytes > container ceiling=%d bytes; increase the container memory limit or KEPLOY_MEMORY_LIMIT_BYTES): %v",
			ErrStoreMocksSpillBudgetExceeded, *residentBytes, *budgetBytes, spillCause)
	}
	return fmt.Errorf("%w (resident=%d bytes > container ceiling=%d bytes; increase the container memory limit or KEPLOY_MEMORY_LIMIT_BYTES)",
		ErrStoreMocksSpillBudgetExceeded, *residentBytes, *budgetBytes)
}

func (st *mockIngestState) debitCommittedSpills(committed []*models.Mock) {
	if st == nil || len(committed) == 0 || len(st.pendingSpillBefore) == 0 {
		return
	}
	for _, cm := range committed {
		before, ok := st.pendingSpillBefore[cm]
		if !ok {
			continue
		}
		delete(st.pendingSpillBefore, cm)
		after := approxResidentMockBytes(cm)
		if freed := before - after; freed > 0 {
			st.residentBytes -= freed
			if st.residentBytes < 0 {
				st.residentBytes = 0
			}
		}
	}
}

func (a *Agent) flushPendingSpills(st *mockIngestState) error {
	if st == nil || st.disk == nil || !st.disk.HasPendingSpills() {
		return nil
	}
	committed, err := st.disk.FlushPendingSpills()
	st.debitCommittedSpills(committed)
	if err != nil {
		st.pendingSpillBefore = nil
		st.spillFailed = true
		st.spillErr = err
		a.logger.Warn("deferred on-disk response spill flush failed; keeping pending mock responses resident",
			zap.Error(err))
		if st.resBudgetBytes > 0 && st.residentBytes > st.resBudgetBytes {
			fresh, ok := proxyPkg.ReadCurrentHardResidentLimit(st.resBudget.InitialCgroupBytes)
			if !ok {
				st.resBudgetBytes = 0
				return nil
			}
			if fresh > st.resBudgetBytes {
				st.resBudgetBytes = fresh
			}
			if st.residentBytes > st.resBudgetBytes {
				return fmt.Errorf("%w (on-disk mock spill failed; resident=%d bytes > container ceiling=%d bytes; increase the container memory limit or KEPLOY_MEMORY_LIMIT_BYTES): %v",
					ErrStoreMocksSpillBudgetExceeded, st.residentBytes, st.resBudgetBytes, err)
			}
		}
		return nil
	}
	return nil
}

// retroactivelySpillResident spills any already-buffered spillable HTTP/Mongo
// mocks in storage.filtered and storage.unfiltered when lazy spill disk
// initialization triggers in lax mode, subtracting the freed response bytes
// from st.residentBytes.
func (a *Agent) retroactivelySpillResident(st *mockIngestState) error {
	if st == nil || st.disk == nil || st.storage == nil {
		return nil
	}
	// Flush any pending Stage 1 deferred spills first so already-spilled mocks
	// have nil HTTPResp/MongoResponses and debited residentBytes before we scan
	// storage.filtered/unfiltered (avoiding duplicate writes or double-counting).
	if st.disk.HasPendingSpills() {
		committed, err := st.disk.FlushPendingSpills()
		st.debitCommittedSpills(committed)
		if err != nil {
			st.pendingSpillBefore = nil
			a.logger.Warn("pending on-disk response spill flush failed before retroactive spill",
				zap.Error(err))
			return err
		}
	}
	// Release accumulated ingest garbage to the OS before retroactive disk
	// writes begin, and step down anonymous RSS every 96 MiB as resident
	// responses are flushed to disk, so anonymous Go heap plus spill-file page
	// cache do not starve Linux cgroup v2 balance_dirty_pages in tight pods.
	const retroSpillFreeStep int64 = 96 << 20
	hadLargeRetro := st.laxResidentRespBytes >= retroSpillFreeStep
	var sinceFreeBytes int64
	if hadLargeRetro {
		debug.FreeOSMemory()
	}
	spillSlice := func(mocks []*models.Mock) error {
		for _, pm := range mocks {
			if !proxyPkg.EligibleForInPlaceResponseSpill(pm) {
				continue
			}
			before := approxResidentMockBytes(pm)
			respBytes := int64(spillableResponseSize(pm))
			queued, committed, err := st.disk.SpillResponseDeferred(pm)
			if st.pendingSpillBefore == nil {
				st.pendingSpillBefore = make(map[*models.Mock]int64)
			}
			st.pendingSpillBefore[pm] = before
			st.debitCommittedSpills(committed)
			if err != nil {
				if !st.disk.HasPendingSpills() {
					st.pendingSpillBefore = nil
				} else {
					delete(st.pendingSpillBefore, pm)
				}
				a.logger.Warn("retroactive on-disk response spill failed; keeping prior mock response resident",
					zap.String("mock", pm.Name), zap.Error(err))
				return err
			}
			if !queued {
				delete(st.pendingSpillBefore, pm)
			}
			if hadLargeRetro {
				sinceFreeBytes += respBytes
				if sinceFreeBytes >= retroSpillFreeStep {
					if st.disk.HasPendingSpills() {
						c2, fErr := st.disk.FlushPendingSpills()
						st.debitCommittedSpills(c2)
						if fErr != nil {
							st.pendingSpillBefore = nil
							a.logger.Warn("retroactive on-disk response spill flush failed; keeping pending mock responses resident",
								zap.Error(fErr))
							return fErr
						}
					}
					debug.FreeOSMemory()
					sinceFreeBytes = 0
				}
			}
		}
		return nil
	}
	if err := spillSlice(st.storage.filtered); err != nil {
		return err
	}
	if err := spillSlice(st.storage.unfiltered); err != nil {
		return err
	}
	if st.disk.HasPendingSpills() {
		committed, err := st.disk.FlushPendingSpills()
		st.debitCommittedSpills(committed)
		if err != nil {
			st.pendingSpillBefore = nil
			a.logger.Warn("retroactive on-disk response spill flush failed; keeping pending mock responses resident",
				zap.Error(err))
			return err
		}
	}
	st.laxResidentRespBytes = 0
	if hadLargeRetro {
		debug.FreeOSMemory()
	}
	return nil
}

func (a *Agent) maybeSpillInPlace(st *mockIngestState, mock *models.Mock, priorInitErr error) (queued bool, beforeBytes int64, err error) {
	// Once an on-disk spill fails (e.g. mid-stream ENOSPC), stop attempting
	// further spills so remaining mocks stay intact in RAM if they still fit
	// under hardResidentBudgetBytes (avoiding spurious 507 or lost responses).
	if st.spillFailed {
		return false, 0, firstNonNilErr(priorInitErr, st.spillErr)
	}
	// On unbounded hosts without an explicit KEPLOY_MOCK_RESIDENT_BUDGET, skip
	// lazy in-place response spilling completely in both strict and lax modes
	// so non-EligibleForDisk answers (e.g. older recordings without a stated
	// lifetime) stay in memory just like main and never touch disk.
	if !st.resBudget.Bounded && !st.resBudget.FromEnv {
		return false, 0, priorInitErr
	}
	spillTrigger := st.resBudget.LaxSpillTriggerBytes()
	if proxyPkg.EligibleForInPlaceResponseSpill(mock) &&
		a.shouldLazySpillLax(st.inPlaceSpillActive, &st.laxResidentRespBytes, st.residentBytes, spillTrigger, mock) {
		d, _ := a.ensureSpillDisk(&st.disk, st.storage, &st.diskInitAttempted, &st.diskInitErr, st.resBudget)
		if d == nil {
			return false, 0, firstNonNilErr(priorInitErr, st.diskInitErr)
		}
		newlyActivated := !st.inPlaceSpillActive
		st.inPlaceSpillActive = true
		if newlyActivated && st.resBudget.FromEnv {
			if retroErr := a.retroactivelySpillResident(st); retroErr != nil {
				st.spillFailed = true
				st.spillErr = retroErr
				return false, 0, retroErr
			}
		} else if !st.resBudget.FromEnv && st.laxResidentRespBytes > 0 {
			needRetro := false
			// Only force immediate Stage 2 retroactive spill when the resident
			// prefix exceeds 90% of GOMEMLIMIT (tight pods where LaxSpillTrigger
			// is at or above GOMEMLIMIT); generous GOMEMLIMIT pods keep the
			// prefix resident until deep (+10%) overflow or hard-ceiling pressure.
			if st.resBudget.HasEffectiveGoMemLimit() && st.laxResidentRespBytes > (st.resBudget.GoMemLimitBytes/100)*90 {
				needRetro = true
			}
			deepBase := st.resBudget.ContainerBytes
			if deepBase <= 0 {
				deepBase = st.resBudget.GoMemLimitBytes
			}
			if !needRetro && deepBase > 0 {
				st.laxOverflowBytes += int64(spillableResponseSize(mock))
				deepTrigger := (deepBase / 100) * 10
				if deepTrigger > 0 && st.laxOverflowBytes >= deepTrigger {
					needRetro = true
				}
			}
			if !needRetro && st.resBudgetBytes > 0 {
				added := approxResidentMockBytes(mock)
				if added > st.resBudgetBytes || st.residentBytes > st.resBudgetBytes-added {
					needRetro = true
				}
			}
			if needRetro {
				if retroErr := a.retroactivelySpillResident(st); retroErr != nil {
					st.spillFailed = true
					st.spillErr = retroErr
					return false, 0, retroErr
				}
			}
		}
		before := approxResidentMockBytes(mock)
		q, committed, sErr := d.SpillResponseDeferred(mock)
		st.debitCommittedSpills(committed)
		if sErr != nil {
			if !d.HasPendingSpills() {
				st.pendingSpillBefore = nil
			}
			st.spillFailed = true
			st.spillErr = sErr
			a.logger.Warn("on-disk response spill failed; keeping mock response resident",
				zap.String("mock", mock.Name), zap.Error(sErr))
			return false, 0, sErr
		}
		return q, before, nil
	}
	// If a non-spillable mock (e.g. Postgres/MySQL/Generic) would push total
	// residentBytes over budget while earlier spillable HTTP/Mongo responses
	// are still buffered in RAM, ensure DiskMocks is open and retroactively
	// spill those buffered responses first so mixed corpora are order-independent.
	if st.laxResidentRespBytes > 0 && st.resBudgetBytes > 0 {
		added := approxResidentMockBytes(mock)
		if added > st.resBudgetBytes || st.residentBytes > st.resBudgetBytes-added {
			d, _ := a.ensureSpillDisk(&st.disk, st.storage, &st.diskInitAttempted, &st.diskInitErr, st.resBudget)
			if d == nil {
				return false, 0, firstNonNilErr(priorInitErr, st.diskInitErr)
			}
			st.inPlaceSpillActive = true
			if retroErr := a.retroactivelySpillResident(st); retroErr != nil {
				st.spillFailed = true
				st.spillErr = retroErr
				return false, 0, retroErr
			}
		}
	}
	return false, 0, priorInitErr
}

// routeAndBoundMock routes one decoded mock to disk, in-place response spill,
// or resident storage and enforces the unified resident memory budget on every
// mock that retains bytes in RAM (filtered or unfiltered, strict or lax,
// healthy /tmp or broken /tmp). Shared by StoreMocksBatch and StoreMocksStream.
func (a *Agent) routeAndBoundMock(st *mockIngestState, mock *models.Mock, isFiltered bool) error {
	flushBeforeBudgetReject := func(queued *bool, spillErr *error) error {
		if st.resBudgetBytes > 0 && st.disk != nil && st.disk.HasPendingSpills() &&
			st.residentBytes+approxResidentMockBytes(mock) > st.resBudgetBytes {
			if fErr := a.flushPendingSpills(st); fErr != nil {
				return fErr
			}
			*queued = false
			if st.spillFailed {
				*spillErr = firstNonNilErr(*spillErr, st.spillErr)
			}
		}
		return nil
	}
	recordQueued := func(queued bool, beforeBytes int64) {
		if !queued {
			return
		}
		if st.pendingSpillBefore == nil {
			st.pendingSpillBefore = make(map[*models.Mock]int64)
		}
		st.pendingSpillBefore[mock] = beforeBytes
	}
	if isFiltered {
		if st.strictDisk && st.disk != nil && proxyPkg.EligibleForDisk(mock) {
			if st.disk.HasPendingSpills() {
				if fErr := a.flushPendingSpills(st); fErr != nil {
					return fErr
				}
			}
			if err := st.disk.Add(mock); err != nil {
				if bErr := checkResidentMockBudget(&st.residentBytes, &st.resBudgetBytes, st.resBudget.InitialCgroupBytes, mock, err); bErr != nil {
					return bErr
				}
				st.filteredDiskWriteFailures++
				st.filteredDiskWriteLastErr = err
				if st.filteredDiskWriteFailures == 1 {
					a.logger.Warn("on-disk mock write failed; keeping mock resident",
						zap.String("mock", mock.Name), zap.Error(err))
				}
				st.storage.filtered = append(st.storage.filtered, mock)
			}
			return nil
		}
		queued, beforeBytes, spillErr := a.maybeSpillInPlace(st, mock, st.diskInitErr)
		if fErr := flushBeforeBudgetReject(&queued, &spillErr); fErr != nil {
			return fErr
		}
		if bErr := checkResidentMockBudget(&st.residentBytes, &st.resBudgetBytes, st.resBudget.InitialCgroupBytes, mock, spillErr); bErr != nil {
			return bErr
		}
		recordQueued(queued, beforeBytes)
		st.storage.filtered = append(st.storage.filtered, mock)
		return nil
	}

	if isUnfilteredWindowSensitive(mock) {
		st.storage.unfilteredWindowSensitive = true
	}
	if isUnfilteredModeSensitive(mock) {
		st.storage.unfilteredModeSensitive = true
	}
	if st.unfilteredDisk != nil {
		if err := st.unfilteredDisk.Add(mock); err != nil {
			if bErr := checkResidentMockBudget(&st.residentBytes, &st.resBudgetBytes, st.resBudget.InitialCgroupBytes, mock, err); bErr != nil {
				return bErr
			}
			st.unfilteredDiskWriteFailures++
			st.unfilteredDiskWriteLastErr = err
			if st.unfilteredDiskWriteFailures == 1 {
				a.logger.Warn("on-disk unfiltered mock write failed; keeping mock resident",
					zap.String("mock", mock.Name), zap.Error(err))
			}
			st.storage.unfiltered = append(st.storage.unfiltered, mock)
		}
		return nil
	}
	queued, beforeBytes, spillErr := a.maybeSpillInPlace(st, mock, firstNonNilErr(st.unfilteredDiskInitErr, st.diskInitErr))
	if fErr := flushBeforeBudgetReject(&queued, &spillErr); fErr != nil {
		return fErr
	}
	if bErr := checkResidentMockBudget(&st.residentBytes, &st.resBudgetBytes, st.resBudget.InitialCgroupBytes, mock, spillErr); bErr != nil {
		return bErr
	}
	recordQueued(queued, beforeBytes)
	st.storage.unfiltered = append(st.storage.unfiltered, mock)
	return nil
}

// ingestStagedMockLocked mirrors StoreMocksStream's per-mock processing so
// batched and legacy streaming produce identical ClientMockStorage state.
// Caller holds st.mu.
func (a *Agent) ingestStagedMockLocked(st *storeMocksStage, mock *models.Mock, idx int) error {
	mock.TestModeInfo.LoadSeq = uint32(idx + 1)
	mock.DeriveLifetime()
	mocknoise.MaterializeCorrelations(a.logger, mock)
	if st.proven {
		st.tally.Add(mock)
		st.storage.dests.add(mock)
	}
	if st.proven && !a.followable(mock) {
		st.storage.noteRefused(mock)
		return nil
	}
	if st.wantAsync && mock.IsAsync() {
		st.asyncMocks = append(st.asyncMocks, mock)
	}
	return a.routeAndBoundMock(&st.mockIngestState, mock, idx < st.header.FilteredCount)
}

// StoreMocksBatch decodes and atomically ingests one bounded batch into an
// active staging session. Batches are idempotent by seq: if seq < nextSeq
// (already committed, e.g. ACK lost to a TCP reset), it returns success without
// duplicating mocks; if seq > nextSeq, it returns *StoreMocksSeqConflictError.
// If decoding fails mid-batch, no mocks from the batch are appended.
func (a *Agent) StoreMocksBatch(ctx context.Context, stagingID string, seq int, header models.MockBatchHeader, dec *gob.Decoder) (models.StoreMocksBatchResp, error) {
	if seq < 0 {
		return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch: invalid negative seq %d", seq)
	}
	if header.Seq != seq {
		return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch: header seq %d does not match query seq %d", header.Seq, seq)
	}
	if header.Count < 0 {
		return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch %d: invalid negative count %d", seq, header.Count)
	}

	st, ok := a.lookupStage(stagingID)
	if !ok {
		return models.StoreMocksBatchResp{}, ErrStoreMocksStageNotFound
	}

	ttl := a.stageTTL()
	st.mu.Lock()
	if st.closed || st.committing {
		st.mu.Unlock()
		return models.StoreMocksBatchResp{}, ErrStoreMocksStageNotFound
	}
	if st.timer != nil {
		st.timer.Reset(ttl)
	}
	if seq < st.nextSeq {
		resp := models.StoreMocksBatchResp{
			IsSuccess:   true,
			StagingID:   stagingID,
			Seq:         seq,
			ExpectedSeq: st.nextSeq,
			Ingested:    st.ingested,
		}
		st.mu.Unlock()
		return resp, nil
	}
	if seq > st.nextSeq {
		expected := st.nextSeq
		st.mu.Unlock()
		return models.StoreMocksBatchResp{
			StagingID:   stagingID,
			Seq:         seq,
			ExpectedSeq: expected,
		}, &StoreMocksSeqConflictError{ExpectedSeq: expected, GotSeq: seq}
	}
	if st.ingested+header.Count > st.total {
		ingested, total := st.ingested, st.total
		st.mu.Unlock()
		return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch %d: count %d exceeds remaining mocks (%d/%d ingested)", seq, header.Count, ingested, total)
	}
	st.mu.Unlock()

	// Decode the full bounded batch before mutating stage state so a mid-batch
	// connection reset or decode error never partially appends mocks. If a
	// sender packs more than batchSpillThresholdBytes of large HTTP/Mongo
	// responses into one batch, spill excess responses to a rollback-safe temp
	// file during decode so batch RAM stays bounded even against older senders.
	batch := make([]*models.Mock, 0, presizeCap(header.Count))
	var batchSpills map[int]batchSpillEntry
	var spiller *batchResponseSpiller
	defer func() {
		spiller.closeAndRemove()
	}()
	var batchRespBytes int64
	for i := 0; i < header.Count; i++ {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return models.StoreMocksBatchResp{}, err
			}
		}
		var m models.Mock
		if err := dec.Decode(&m); err != nil {
			return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch %d: decode mock %d/%d: %w", seq, i+1, header.Count, err)
		}
		if err := coreAgent.AdmitMock(&m); err != nil {
			return models.StoreMocksBatchResp{}, err
		}
		if respSz := spillableResponseSize(&m); respSz >= batchSpillMinRespBytes {
			// Skip spilling on the last mock in the batch (nothing remains to
			// decode) and when spilling has been disabled after a prior error.
			if batchRespBytes+int64(respSz) > batchSpillThresholdBytes && i+1 < header.Count && (spiller == nil || !spiller.disabled) {
				if spiller == nil {
					spiller = &batchResponseSpiller{}
					batchSpills = make(map[int]batchSpillEntry)
				}
				entry, err := spiller.spill(&m)
				if err != nil {
					spiller.disabled = true
					if a.logger != nil {
						a.logger.Warn("batch response spill unavailable; keeping remaining batch responses resident",
							zap.Int("seq", seq),
							zap.Int("mockIndex", i+1),
							zap.Int("batchCount", header.Count),
							zap.Error(err))
					}
					batchRespBytes += int64(respSz)
				} else {
					batchSpills[len(batch)] = entry
					batchSpillHooksMu.RLock()
					onSpill := testOnBatchSpill
					batchSpillHooksMu.RUnlock()
					if onSpill != nil {
						onSpill(len(batch), &m, spiller)
					}
				}
			} else {
				batchRespBytes += int64(respSz)
			}
		}
		batch = append(batch, &m)
	}

	var removeStage bool
	defer func() {
		if removeStage {
			a.stagingMu.Lock()
			if cur, ok := a.staging[stagingID]; ok && cur == st {
				delete(a.staging, stagingID)
			}
			a.stagingMu.Unlock()
		}
	}()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.committing {
		return models.StoreMocksBatchResp{}, ErrStoreMocksStageNotFound
	}
	if st.timer != nil {
		st.timer.Reset(ttl)
	}
	if seq < st.nextSeq {
		// Another retry already committed this seq while we were decoding.
		return models.StoreMocksBatchResp{
			IsSuccess:   true,
			StagingID:   stagingID,
			Seq:         seq,
			ExpectedSeq: st.nextSeq,
			Ingested:    st.ingested,
		}, nil
	}
	if seq > st.nextSeq {
		return models.StoreMocksBatchResp{
			StagingID:   stagingID,
			Seq:         seq,
			ExpectedSeq: st.nextSeq,
		}, &StoreMocksSeqConflictError{ExpectedSeq: st.nextSeq, GotSeq: seq}
	}
	if st.ingested+len(batch) > st.total {
		return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch %d: count %d exceeds remaining mocks (%d/%d ingested)", seq, len(batch), st.ingested, st.total)
	}

	baseIdx := st.ingested
	for j, mock := range batch {
		if entry, ok := batchSpills[j]; ok {
			batchSpillHooksMu.RLock()
			beforeRestore := testBeforeBatchRestore
			batchSpillHooksMu.RUnlock()
			if beforeRestore != nil {
				beforeRestore(j, spiller)
			}
			if err := spiller.restore(mock, entry); err != nil {
				// Mocks 0..j-1 may already have been appended to st; close and
				// remove the stage so retries receive ErrStoreMocksStageNotFound
				// and restart cleanly instead of duplicating earlier mocks.
				st.closeLocked()
				removeStage = true
				return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch %d: restore spilled mock %d/%d: %w", seq, j+1, len(batch), err)
			}
		}
		if err := a.ingestStagedMockLocked(st, mock, baseIdx+j); err != nil {
			st.closeLocked()
			removeStage = true
			return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch %d: ingest mock %d/%d: %w", seq, j+1, len(batch), err)
		}
		batch[j] = nil
	}
	if err := a.flushPendingSpills(&st.mockIngestState); err != nil {
		st.closeLocked()
		removeStage = true
		return models.StoreMocksBatchResp{}, fmt.Errorf("storemocks batch %d: %w", seq, err)
	}
	st.ingested += len(batch)
	st.nextSeq++

	return models.StoreMocksBatchResp{
		IsSuccess:   true,
		StagingID:   stagingID,
		Seq:         seq,
		ExpectedSeq: st.nextSeq,
		Ingested:    st.ingested,
	}, nil
}

// CommitStoreMocks finalizes and atomically publishes a completed staging
// session. Repeating CommitStoreMocks with the same stagingID while commit is
// in flight waits for the in-flight commit result, and repeating it after commit
// is idempotent so a lost commit ACK can be retried cleanly without a 404.
func (a *Agent) CommitStoreMocks(ctx context.Context, stagingID string) error {
	if stagingID == "" {
		return ErrStoreMocksStageNotFound
	}
	a.stagingMu.Lock()
	if stagingID == a.lastCommittedStagingID {
		a.stagingMu.Unlock()
		return nil
	}
	st, ok := a.staging[stagingID]
	a.stagingMu.Unlock()
	if !ok {
		return ErrStoreMocksStageNotFound
	}

	st.mu.Lock()
	if st.committing {
		done := st.commitDone
		st.mu.Unlock()
		select {
		case <-done:
			return st.commitErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if st.closed {
		st.mu.Unlock()
		return ErrStoreMocksStageNotFound
	}
	if st.ingested != st.total {
		ingested, total := st.ingested, st.total
		st.mu.Unlock()
		return fmt.Errorf("%w: received %d/%d mocks", ErrStoreMocksIncomplete, ingested, total)
	}
	if err := a.flushPendingSpills(&st.mockIngestState); err != nil {
		st.closeLocked()
		st.mu.Unlock()
		a.stagingMu.Lock()
		if cur, ok := a.staging[stagingID]; ok && cur == st {
			delete(a.staging, stagingID)
		}
		a.stagingMu.Unlock()
		return fmt.Errorf("storemocks commit: %w", err)
	}
	st.committing = true
	commitDone := make(chan struct{})
	st.commitDone = commitDone
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	disk := st.disk
	unfilteredDisk := st.unfilteredDisk
	storage := st.storage
	asyncMocks := st.asyncMocks
	proven := st.proven
	tally := st.tally
	diskWriteSummary := st.mockIngestState
	st.mu.Unlock()

	var commitErr error
	defer func() {
		if commitErr != nil {
			if disk != nil {
				_ = disk.Close()
			}
			if unfilteredDisk != nil {
				_ = unfilteredDisk.Close()
			}
		}
		st.commitErr = commitErr

		a.stagingMu.Lock()
		if commitErr == nil {
			a.lastCommittedStagingID = stagingID
		}
		if cur, ok := a.staging[stagingID]; ok && cur == st {
			delete(a.staging, stagingID)
		}
		a.stagingMu.Unlock()

		st.mu.Lock()
		st.closed = true
		st.disk = nil
		st.unfilteredDisk = nil
		st.mu.Unlock()

		close(commitDone)
	}()

	if unfilteredDisk != nil {
		if err := unfilteredDisk.Flush(); err != nil {
			commitErr = fmt.Errorf("storemocks commit: flush the unfiltered on-disk store: %w", err)
			return commitErr
		}
		unfilteredDisk.Finalize()
	}
	if disk != nil {
		if err := disk.Flush(); err != nil {
			commitErr = fmt.Errorf("storemocks commit: flush the on-disk store: %w", err)
			return commitErr
		}
		disk.Finalize()
		statements, err := disk.LoadStatements()
		if err != nil {
			commitErr = fmt.Errorf("storemocks commit: read the statement catalog from the on-disk store: %w", err)
			return commitErr
		}
		storage.statements = statements
	}
	if unfilteredDisk != nil {
		unfStatements, err := unfilteredDisk.LoadStatements()
		if err != nil {
			commitErr = fmt.Errorf("storemocks commit: read the statement catalog from the unfiltered on-disk store: %w", err)
			return commitErr
		}
		if len(unfStatements) > 0 {
			storage.statements = dedupByName(storage.statements, unfStatements)
		}
	}
	if proven {
		containerkey.Default.SetRecorded(&tally)
	}
	diskWriteSummary.logDiskWriteFailureSummary(a.logger)
	if disk != nil || unfilteredDisk != nil {
		ptOnDisk, ptSpilled, ptDiskBytes, ptResBytes := 0, 0, int64(0), int64(0)
		if disk != nil {
			ptOnDisk = disk.Len()
			ptSpilled = disk.SpilledResponses()
			ptDiskBytes = disk.DiskBytes()
			ptResBytes = disk.ResidentBytes()
		}
		unfOnDisk, unfSpilled, unfDiskBytes, unfResBytes := 0, 0, int64(0), int64(0)
		if unfilteredDisk != nil {
			unfOnDisk = unfilteredDisk.Len()
			unfSpilled = unfilteredDisk.SpilledResponses()
			unfDiskBytes = unfilteredDisk.DiskBytes()
			unfResBytes = unfilteredDisk.ResidentBytes()
		}
		a.logger.Info("agent mock residency: per-test mocks parked on disk (windowed)",
			zap.Int("onDisk", ptOnDisk),
			zap.Int("spilledResponses", ptSpilled),
			zap.Int64("diskBytes", ptDiskBytes),
			zap.Int64("residentBytes", ptResBytes),
			zap.Int("residentPerTest", len(storage.filtered)),
			zap.Int("residentConfig", len(storage.unfiltered)),
			zap.Int("unfilteredOnDisk", unfOnDisk),
			zap.Int("unfilteredSpilledResponses", unfSpilled),
			zap.Int64("unfilteredDiskBytes", unfDiskBytes),
			zap.Int64("unfilteredResidentBytes", unfResBytes))
	}

	a.finalizeClientMocks(ctx, storage)
	a.loadAsyncIntoProxy(asyncMocks)

	a.logger.Debug("Successfully stored batched mocks for client",
		zap.String("stagingId", stagingID),
		zap.Int("filtered", len(storage.filtered)),
		zap.Int("unfiltered", len(storage.unfiltered)))
	return nil
}

// AbortStoreMocks closes and deletes an active staging session (best-effort,
// idempotent).
func (a *Agent) AbortStoreMocks(_ context.Context, stagingID string) error {
	if stagingID == "" {
		return nil
	}
	a.stagingMu.Lock()
	st, ok := a.staging[stagingID]
	if ok {
		delete(a.staging, stagingID)
	}
	a.stagingMu.Unlock()

	if ok && st != nil {
		st.mu.Lock()
		st.closeLocked()
		st.mu.Unlock()
	}
	return nil
}

// closeAllStaging closes every active staging session's DiskMocks store and
// stops its expiry timer during agent shutdown.
func (a *Agent) closeAllStaging() {
	a.stagingMu.Lock()
	active := make([]*storeMocksStage, 0, len(a.staging))
	for id, st := range a.staging {
		active = append(active, st)
		delete(a.staging, id)
	}
	a.stagingMu.Unlock()

	for _, st := range active {
		st.mu.Lock()
		st.closeLocked()
		st.mu.Unlock()
	}
}
