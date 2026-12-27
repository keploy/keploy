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
	// defaultDiskStoreMemCapBytes caps DiskMocks' normal in-memory encoded
	// record cache (matching DiskMocks' default residentBudgetBytes) when no
	// container memory budget scales it lower. Larger sets stream directly to
	// the unlinked temp file (hot in the OS page cache) without pinning tens
	// of MiB in Go heap.
	defaultDiskStoreMemCapBytes int64 = 512 << 10
	minDiskStoreMemCapBytes     int64 = 128 << 10

	// defaultDiskStoreFallbackCapBytes / minDiskStoreFallbackCapBytes preserve
	// the legacy in-memory ceiling (up to 64 MiB, scaled to B/8, floor 4 MiB)
	// ONLY as a fail-open fallback if /tmp runs out of space during upload.
	defaultDiskStoreFallbackCapBytes int64 = 64 << 20
	minDiskStoreFallbackCapBytes     int64 = 4 << 20
	unfilteredDiskFallbackCapBytes   int64 = 8 << 20

	// batchSpillThresholdBytes bounds how much spillable HTTP/Mongo response
	// payload StoreMocksBatch keeps in RAM across a single batch decode before
	// streaming subsequent large responses to a temporary rollback-safe spill
	// file (protecting the agent even if an older sender packs many multi-MB
	// mocks into one batch).
	batchSpillThresholdBytes int64 = 8 << 20
	batchSpillMinRespBytes   int   = 8 * 1024
)

func diskStoreMemBudgetBytes(resBudget proxyPkg.MockMemoryBudget) int64 {
	capBytes := defaultDiskStoreMemCapBytes
	if resBudget.BudgetBytes > 0 {
		if scaled := resBudget.BudgetBytes / 512; scaled < capBytes {
			capBytes = scaled
		}
	}
	if capBytes < minDiskStoreMemCapBytes {
		capBytes = minDiskStoreMemCapBytes
	}
	return capBytes
}

func diskStoreFallbackMemBudgetBytes(resBudget proxyPkg.MockMemoryBudget) int64 {
	capBytes := defaultDiskStoreFallbackCapBytes
	if resBudget.BudgetBytes > 0 {
		if scaled := resBudget.BudgetBytes / 8; scaled < capBytes {
			capBytes = scaled
		}
	}
	if capBytes < minDiskStoreFallbackCapBytes {
		capBytes = minDiskStoreFallbackCapBytes
	}
	return capBytes
}

func unfilteredDiskFallbackMemBudgetBytes(resBudget proxyPkg.MockMemoryBudget) int64 {
	capBytes := unfilteredDiskFallbackCapBytes
	if scaled := resBudget.BudgetBytes / 16; scaled > 0 && scaled < capBytes {
		capBytes = scaled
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
		f, err := os.CreateTemp("", "keploy-batch-spill-*.gob")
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
		if m.Spec.HTTPResp != nil {
			return len(m.Spec.HTTPResp.Body)
		}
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
			case *models.MongoOpReply:
				if v != nil {
					for _, doc := range v.Documents {
						n += len(doc)
					}
				}
			case *models.MongoOpCompressed:
				if v != nil {
					n += len(v.CompressedData)
				}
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

type storeMocksStage struct {
	id             string
	header         models.MockStreamHeader
	total          int
	storage        *ClientMockStorage
	disk           *proxyPkg.DiskMocks
	unfilteredDisk *proxyPkg.DiskMocks
	asyncMocks     []*models.Mock
	wantAsync      bool
	proven         bool
	tally          containerkey.RecordedTally
	originBuilder  *integrations.OriginIndexBuilder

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
		if s.originBuilder != nil {
			s.originBuilder.Abort()
			s.originBuilder = nil
		}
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
	var disk *proxyPkg.DiskMocks
	if pkg.IsStrictMockWindow(a.config != nil && a.config.Test.StrictMockWindow) || a.stagesMockReplay() {
		d, diskErr := proxyPkg.NewDiskMocksWithBudget(a.logger, diskStoreMemBudgetBytes(resBudget))
		if diskErr != nil {
			a.logger.Warn("on-disk mock store unavailable; keeping per-test mocks resident", zap.Error(diskErr))
		} else {
			d.SetDiskFallbackBudget(diskStoreFallbackMemBudgetBytes(resBudget))
			d.SetIndexBudget(resBudget.IndexBudgetBytes)
			d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			if capBytes := resBudget.BudgetBytes / 4; capBytes > 0 && capBytes < (128<<20) {
				d.SetStartupCacheBudget(capBytes)
			}
			disk = d
		}
	}
	var unfilteredDisk *proxyPkg.DiskMocks
	if req.UnfilteredCount > 0 && (disk != nil || req.UnfilteredCount > unfilteredResidentLimit || int64(req.UnfilteredCount)*3072 > resBudget.BudgetBytes) {
		unfMemCap := int64(unfilteredDiskBudgetBytes)
		if scaled := resBudget.BudgetBytes / 1024; scaled > 0 && scaled < unfMemCap {
			unfMemCap = scaled
		}
		ud, udErr := proxyPkg.NewDiskMocksWithBudget(a.logger, unfMemCap)
		if udErr != nil {
			a.logger.Warn("on-disk unfiltered mock store unavailable; keeping unfiltered mocks resident", zap.Error(udErr))
		} else {
			ud.SetDiskFallbackBudget(unfilteredDiskFallbackMemBudgetBytes(resBudget))
			ud.SetIndexBudget(resBudget.IndexBudgetBytes)
			ud.SetSortByReqTime()
			ud.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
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
	var originBuilder *integrations.OriginIndexBuilder
	if proven {
		storage.dests = recordedDests{}
		originBuilder = integrations.NewOriginIndexBuilder()
	}

	id := rand.Text()
	st := &storeMocksStage{
		id:             id,
		header:         models.MockStreamHeader{FilteredCount: req.FilteredCount, UnfilteredCount: req.UnfilteredCount},
		total:          total,
		storage:        storage,
		disk:           disk,
		unfilteredDisk: unfilteredDisk,
		wantAsync:      a.wantsAsyncMocks(),
		proven:         proven,
		originBuilder:  originBuilder,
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

// prepareStagedMockLocked runs per-mock metadata derivation, container-key
// tallying, destination tracking, and followability checks once per mock.
// Returns false if the mock was refused. Caller holds st.mu.
func (a *Agent) prepareStagedMockLocked(st *storeMocksStage, mock *models.Mock, idx int) bool {
	mock.TestModeInfo.LoadSeq = uint32(idx + 1)
	mock.DeriveLifetime()
	mocknoise.MaterializeCorrelations(a.logger, mock)
	if st.proven {
		st.tally.Add(mock)
		st.storage.dests.add(mock)
	}
	if st.proven && !a.followable(mock) {
		st.storage.noteRefused(mock)
		return false
	}
	return true
}

// routeStagedMockLocked routes an admitted mock into async collection and its
// target on-disk or resident tier. Caller holds st.mu.
func (a *Agent) routeStagedMockLocked(st *storeMocksStage, mock *models.Mock, idx int) {
	if st.wantAsync && mock.IsAsync() {
		st.asyncMocks = append(st.asyncMocks, mock)
	}
	if idx < st.header.FilteredCount {
		if st.disk != nil && proxyPkg.EligibleForDisk(mock) {
			if err := st.disk.Add(mock); err != nil {
				a.logger.Warn("on-disk mock write failed; keeping mock resident",
					zap.String("mock", mock.Name), zap.Error(err))
				st.storage.filtered = append(st.storage.filtered, mock)
			}
		} else {
			st.storage.filtered = append(st.storage.filtered, mock)
		}
	} else {
		if isUnfilteredWindowSensitive(mock) {
			st.storage.unfilteredWindowSensitive = true
		}
		if isUnfilteredModeSensitive(mock) {
			st.storage.unfilteredModeSensitive = true
		}
		if st.unfilteredDisk != nil {
			if err := st.unfilteredDisk.Add(mock); err != nil {
				a.logger.Warn("on-disk unfiltered mock write failed; keeping mock resident",
					zap.String("mock", mock.Name), zap.Error(err))
				st.storage.unfiltered = append(st.storage.unfiltered, mock)
			}
		} else {
			st.storage.unfiltered = append(st.storage.unfiltered, mock)
		}
	}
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
	// When no responses in this batch were spilled to the temp batch spiller
	// and multiple mocks arrived together, prepare metadata once and run
	// OriginIndexBuilder.AddBatch so large documents (e.g. 60 x 550 KB)
	// extract tokens across multiple CPUs in parallel while merging in strict
	// sequential order before DiskMocks.Add spills responses.
	if st.originBuilder != nil && !st.originBuilder.Failed() && len(batch) > 1 && len(batchSpills) == 0 {
		admitted := make([]*models.Mock, 0, len(batch))
		admittedIdx := make([]int, 0, len(batch))
		names := make([]string, 0, len(batch))
		for j, mock := range batch {
			if mock == nil {
				continue
			}
			idx := baseIdx + j
			if !a.prepareStagedMockLocked(st, mock, idx) {
				batch[j] = nil
				continue
			}
			admitted = append(admitted, mock)
			admittedIdx = append(admittedIdx, idx)
			names = append(names, fmt.Sprintf("__staged_%d", idx+1))
			batch[j] = nil
		}
		st.originBuilder.AddBatch(admitted, names)
		for k, mock := range admitted {
			a.routeStagedMockLocked(st, mock, admittedIdx[k])
			admitted[k] = nil
		}
	} else {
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
			idx := baseIdx + j
			if a.prepareStagedMockLocked(st, mock, idx) {
				if st.originBuilder != nil && !st.originBuilder.Failed() {
					st.originBuilder.AddMock(mock, fmt.Sprintf("__staged_%d", idx+1))
				}
				a.routeStagedMockLocked(st, mock, idx)
			}
			batch[j] = nil
		}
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
	originBuilder := st.originBuilder
	st.originBuilder = nil
	st.mu.Unlock()

	var commitErr error
	defer func() {
		if commitErr != nil {
			if originBuilder != nil {
				originBuilder.Abort()
			}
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

	if proven {
		containerkey.Default.SetRecorded(&tally)
	}
	if originBuilder != nil {
		// Freeze before flush/statement loads and strictly before
		// finalizeClientMocks publishes storage.
		storage.originIdx = originBuilder.Freeze()
		originBuilder = nil
	}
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
