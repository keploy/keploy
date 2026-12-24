package reportdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

const (
	// DefaultSpillThresholdBytes is the per-set byte threshold (64 MiB) past
	// which TestReport spills stored TestResult rows into an unlinked temp
	// file in os.TempDir() ($TMPDIR).
	DefaultSpillThresholdBytes int64 = 64 << 20

	// EnvReportSpillThresholdBytes optionally overrides
	// TestReport.SpillThresholdBytes and DefaultSpillThresholdBytes when set
	// to an integer number of bytes (negative disables spilling).
	EnvReportSpillThresholdBytes = "KEPLOY_REPORT_SPILL_THRESHOLD_BYTES"

	maxRetainedEncBuf = 1 << 20
)

func (fe *TestReport) effectiveSpillThresholdBytes() int64 {
	if raw := strings.TrimSpace(os.Getenv(EnvReportSpillThresholdBytes)); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err == nil && n != 0 {
			return n
		}
		if fe.Logger != nil {
			fe.Logger.Warn("ignoring invalid KEPLOY_REPORT_SPILL_THRESHOLD_BYTES value", zap.String("value", raw))
		}
	}
	if fe.SpillThresholdBytes != 0 {
		return fe.SpillThresholdBytes
	}
	return DefaultSpillThresholdBytes
}

// spillHandle owns an open temporary spill file with atomic refcounting so
// streaming readers can iterate after releasing TestReport.m without racing
// ClearTestCaseResults or Close.
type spillHandle struct {
	f    *os.File
	path string // non-empty on Windows where open files cannot be unlinked
	refs atomic.Int32
}

func newSpillHandle() (*spillHandle, error) {
	f, path, err := openSpillFile()
	if err != nil {
		return nil, err
	}
	h := &spillHandle{f: f, path: path}
	h.refs.Store(1)
	return h, nil
}

func (h *spillHandle) retain() {
	if h != nil {
		h.refs.Add(1)
	}
}

func (h *spillHandle) release() error {
	if h == nil {
		return nil
	}
	if h.refs.Add(-1) != 0 {
		return nil
	}
	var firstErr error
	if h.f != nil {
		if err := h.f.Close(); err != nil {
			firstErr = err
		}
		h.f = nil
	}
	if h.path != "" {
		if err := os.Remove(h.path); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
		h.path = ""
	}
	return firstErr
}

type verdictEntry struct {
	testCaseID string
	status     models.TestStatus
	unsent     bool
}

// isUnsentTestResult reports whether r was never sent to the application
// (either every template failure was a load-time refusal, or the selected test
// case was not on disk) so --must-pass keeps it rather than deleting it.
func isUnsentTestResult(r *models.TestResult) bool {
	if r.FailureInfo.NotFound != "" {
		return true
	}
	if len(r.TemplateFailures) == 0 {
		return false
	}
	for _, f := range r.TemplateFailures {
		if !f.Refused {
			return false
		}
	}
	return true
}

// Non-nil empty slice/map and zero-struct pointer masks preserved across gob
// encoding so YAML and JSON output from spilled rows stays byte-identical to
// in-memory rows.
const (
	maskReqHeader uint32 = 1 << iota
	maskReqURLParams
	maskResHeader
	maskGrpcReqPseudo
	maskGrpcReqOrdinary
	maskGrpcResPseudo
	maskGrpcResOrdinary
	maskNoise
	maskHeadersResult
	maskTrailerResult
	maskBodyResult
	maskDepResult
	maskMockMismatchesPtr
	maskClockFreezePtr
	maskGrpcDecodePtr
	maskAssessmentPtr
	maskFailureMockMismatchPtr
)

type spilledRecord struct {
	Result         models.TestResult
	NonNilMask     uint32
	EmptyHdrExpIdx []int
	EmptyHdrActIdx []int
	EmptyTrlExpIdx []int
	EmptyTrlActIdx []int
	EmptyDepMeta   []int
}

func makeSpilledRecord(r models.TestResult) spilledRecord {
	var mask uint32
	if r.Req.Header != nil && len(r.Req.Header) == 0 {
		mask |= maskReqHeader
	}
	if r.Req.URLParams != nil && len(r.Req.URLParams) == 0 {
		mask |= maskReqURLParams
	}
	if r.Res.Header != nil && len(r.Res.Header) == 0 {
		mask |= maskResHeader
	}
	if r.GrpcReq.Headers.PseudoHeaders != nil && len(r.GrpcReq.Headers.PseudoHeaders) == 0 {
		mask |= maskGrpcReqPseudo
	}
	if r.GrpcReq.Headers.OrdinaryHeaders != nil && len(r.GrpcReq.Headers.OrdinaryHeaders) == 0 {
		mask |= maskGrpcReqOrdinary
	}
	if r.GrpcRes.Headers.PseudoHeaders != nil && len(r.GrpcRes.Headers.PseudoHeaders) == 0 {
		mask |= maskGrpcResPseudo
	}
	if r.GrpcRes.Headers.OrdinaryHeaders != nil && len(r.GrpcRes.Headers.OrdinaryHeaders) == 0 {
		mask |= maskGrpcResOrdinary
	}
	if r.Noise != nil && len(r.Noise) == 0 {
		mask |= maskNoise
	}
	if r.Result.HeadersResult != nil && len(r.Result.HeadersResult) == 0 {
		mask |= maskHeadersResult
	}
	if r.Result.TrailerResult != nil && len(r.Result.TrailerResult) == 0 {
		mask |= maskTrailerResult
	}
	if r.Result.BodyResult != nil && len(r.Result.BodyResult) == 0 {
		mask |= maskBodyResult
	}
	if r.Result.DepResult != nil && len(r.Result.DepResult) == 0 {
		mask |= maskDepResult
	}
	if r.MockMismatches != nil {
		mask |= maskMockMismatchesPtr
	}
	if r.ClockFreeze != nil {
		mask |= maskClockFreezePtr
	}
	if r.Result.GrpcDecode != nil {
		mask |= maskGrpcDecodePtr
	}
	if r.FailureInfo.Assessment != nil {
		mask |= maskAssessmentPtr
	}
	if r.FailureInfo.MockMismatch != nil {
		mask |= maskFailureMockMismatchPtr
	}

	var emptyExp, emptyAct, emptyTrlExp, emptyTrlAct, emptyDep []int
	for i := range r.Result.HeadersResult {
		if r.Result.HeadersResult[i].Expected.Value != nil && len(r.Result.HeadersResult[i].Expected.Value) == 0 {
			emptyExp = append(emptyExp, i)
		}
		if r.Result.HeadersResult[i].Actual.Value != nil && len(r.Result.HeadersResult[i].Actual.Value) == 0 {
			emptyAct = append(emptyAct, i)
		}
	}
	for i := range r.Result.TrailerResult {
		if r.Result.TrailerResult[i].Expected.Value != nil && len(r.Result.TrailerResult[i].Expected.Value) == 0 {
			emptyTrlExp = append(emptyTrlExp, i)
		}
		if r.Result.TrailerResult[i].Actual.Value != nil && len(r.Result.TrailerResult[i].Actual.Value) == 0 {
			emptyTrlAct = append(emptyTrlAct, i)
		}
	}
	for i := range r.Result.DepResult {
		if r.Result.DepResult[i].Meta != nil && len(r.Result.DepResult[i].Meta) == 0 {
			emptyDep = append(emptyDep, i)
		}
	}

	return spilledRecord{
		Result:         r,
		NonNilMask:     mask,
		EmptyHdrExpIdx: emptyExp,
		EmptyHdrActIdx: emptyAct,
		EmptyTrlExpIdx: emptyTrlExp,
		EmptyTrlActIdx: emptyTrlAct,
		EmptyDepMeta:   emptyDep,
	}
}

func (rec *spilledRecord) restoreNonNil() {
	m := rec.NonNilMask
	r := &rec.Result
	if m&maskReqHeader != 0 && r.Req.Header == nil {
		r.Req.Header = map[string]string{}
	}
	if m&maskReqURLParams != 0 && r.Req.URLParams == nil {
		r.Req.URLParams = map[string]string{}
	}
	if m&maskResHeader != 0 && r.Res.Header == nil {
		r.Res.Header = map[string]string{}
	}
	if m&maskGrpcReqPseudo != 0 && r.GrpcReq.Headers.PseudoHeaders == nil {
		r.GrpcReq.Headers.PseudoHeaders = map[string]string{}
	}
	if m&maskGrpcReqOrdinary != 0 && r.GrpcReq.Headers.OrdinaryHeaders == nil {
		r.GrpcReq.Headers.OrdinaryHeaders = map[string]string{}
	}
	if m&maskGrpcResPseudo != 0 && r.GrpcRes.Headers.PseudoHeaders == nil {
		r.GrpcRes.Headers.PseudoHeaders = map[string]string{}
	}
	if m&maskGrpcResOrdinary != 0 && r.GrpcRes.Headers.OrdinaryHeaders == nil {
		r.GrpcRes.Headers.OrdinaryHeaders = map[string]string{}
	}
	if m&maskNoise != 0 && r.Noise == nil {
		r.Noise = models.Noise{}
	}
	if m&maskHeadersResult != 0 && r.Result.HeadersResult == nil {
		r.Result.HeadersResult = []models.HeaderResult{}
	}
	if m&maskTrailerResult != 0 && r.Result.TrailerResult == nil {
		r.Result.TrailerResult = []models.HeaderResult{}
	}
	if m&maskBodyResult != 0 && r.Result.BodyResult == nil {
		r.Result.BodyResult = []models.BodyResult{}
	}
	if m&maskDepResult != 0 && r.Result.DepResult == nil {
		r.Result.DepResult = []models.DepResult{}
	}
	if m&maskMockMismatchesPtr != 0 && r.MockMismatches == nil {
		r.MockMismatches = &models.MockMismatchInfo{}
	}
	if m&maskClockFreezePtr != 0 && r.ClockFreeze == nil {
		r.ClockFreeze = &models.ClockFreezeInfo{}
	}
	if m&maskGrpcDecodePtr != 0 && r.Result.GrpcDecode == nil {
		r.Result.GrpcDecode = &models.GrpcDecodeInfo{}
	}
	if m&maskAssessmentPtr != 0 && r.FailureInfo.Assessment == nil {
		r.FailureInfo.Assessment = &models.FailureAssessment{}
	}
	if m&maskFailureMockMismatchPtr != 0 && r.FailureInfo.MockMismatch == nil {
		r.FailureInfo.MockMismatch = &models.MockMismatchInfo{}
	}
	for _, idx := range rec.EmptyHdrExpIdx {
		if idx >= 0 && idx < len(r.Result.HeadersResult) && r.Result.HeadersResult[idx].Expected.Value == nil {
			r.Result.HeadersResult[idx].Expected.Value = []string{}
		}
	}
	for _, idx := range rec.EmptyHdrActIdx {
		if idx >= 0 && idx < len(r.Result.HeadersResult) && r.Result.HeadersResult[idx].Actual.Value == nil {
			r.Result.HeadersResult[idx].Actual.Value = []string{}
		}
	}
	for _, idx := range rec.EmptyTrlExpIdx {
		if idx >= 0 && idx < len(r.Result.TrailerResult) && r.Result.TrailerResult[idx].Expected.Value == nil {
			r.Result.TrailerResult[idx].Expected.Value = []string{}
		}
	}
	for _, idx := range rec.EmptyTrlActIdx {
		if idx >= 0 && idx < len(r.Result.TrailerResult) && r.Result.TrailerResult[idx].Actual.Value == nil {
			r.Result.TrailerResult[idx].Actual.Value = []string{}
		}
	}
	for _, idx := range rec.EmptyDepMeta {
		if idx >= 0 && idx < len(r.Result.DepResult) && r.Result.DepResult[idx].Meta == nil {
			r.Result.DepResult[idx].Meta = []models.DepMetaResult{}
		}
	}
}

// resultBucket stores a single (testRunID, testSetID)'s TestResult rows.
// Rows stay in memory until the estimated byte footprint exceeds the spill
// threshold, at which point they transition to an unlinked temp file in
// os.TempDir(). All methods require the caller to hold TestReport.m.
type resultBucket struct {
	mem            []models.TestResult
	estBytes       int64
	count          int
	handle         *spillHandle
	encBuf         bytes.Buffer
	enc            *gob.Encoder
	spillBytes     int64
	spilledCount   int
	spillDisabled  bool
	warnedSpill    bool
	verdicts       []verdictEntry
	verdictsSynced bool
}

func (b *resultBucket) spilled() bool {
	return b.handle != nil
}

func (b *resultBucket) append(r *models.TestResult, threshold int64, logger *zap.Logger) {
	row := *r
	sz := estimateTestResultBytes(&row)
	b.count++
	b.estBytes += sz

	// Already spilled: encode directly to the temp file without accumulating
	// in memory (falling back to b.mem on a disk write error).
	if b.handle != nil {
		b.verdicts = append(b.verdicts, verdictEntry{
			testCaseID: row.TestCaseID,
			status:     row.Status,
			unsent:     isUnsentTestResult(&row),
		})
		if b.spillDisabled {
			b.mem = append(b.mem, row)
			return
		}
		if err := b.writeSpillRow(row); err != nil {
			b.spillDisabled = true
			if !b.warnedSpill && logger != nil {
				b.warnedSpill = true
				logger.Warn("failed to spill test result to temporary file; keeping remaining rows in memory", zap.Error(err))
			}
			b.mem = append(b.mem, row)
		}
		return
	}

	// Below threshold or spilling disabled: keep in memory.
	if threshold < 0 || b.spillDisabled || b.estBytes <= threshold {
		b.mem = append(b.mem, row)
		if b.verdictsSynced {
			b.verdicts = append(b.verdicts, verdictEntry{
				testCaseID: row.TestCaseID,
				status:     row.Status,
				unsent:     isUnsentTestResult(&row),
			})
		}
		return
	}

	// Crossed threshold: spill all existing rows plus the new row.
	if err := b.transitionToSpill(row, logger); err != nil {
		b.spillDisabled = true
		if !b.warnedSpill && logger != nil {
			b.warnedSpill = true
			logger.Warn("failed to open temporary spill file for test results; keeping rows in memory", zap.Error(err))
		}
		b.mem = append(b.mem, row)
		if b.verdictsSynced {
			b.verdicts = append(b.verdicts, verdictEntry{
				testCaseID: row.TestCaseID,
				status:     row.Status,
				unsent:     isUnsentTestResult(&row),
			})
		}
	}
}

func (b *resultBucket) transitionToSpill(next models.TestResult, logger *zap.Logger) error {
	h, err := newSpillHandle()
	if err != nil {
		return err
	}
	b.handle = h
	b.encBuf.Reset()
	b.enc = gob.NewEncoder(&b.encBuf)
	b.spillBytes = 0
	b.spilledCount = 0

	// Snapshot lightweight verdict entries before releasing the in-memory slice.
	verdicts := make([]verdictEntry, 0, len(b.mem)+1)
	for i := range b.mem {
		verdicts = append(verdicts, verdictEntry{
			testCaseID: b.mem[i].TestCaseID,
			status:     b.mem[i].Status,
			unsent:     isUnsentTestResult(&b.mem[i]),
		})
	}
	verdicts = append(verdicts, verdictEntry{
		testCaseID: next.TestCaseID,
		status:     next.Status,
		unsent:     isUnsentTestResult(&next),
	})

	for i := range b.mem {
		if err := b.writeSpillRow(b.mem[i]); err != nil {
			// Roll back the failed transition cleanly: drop the temp file and
			// keep the original b.mem intact for the caller to append next.
			_ = b.handle.release()
			b.handle = nil
			b.enc = nil
			b.encBuf = bytes.Buffer{}
			b.spillBytes = 0
			b.spilledCount = 0
			return err
		}
	}
	if err := b.writeSpillRow(next); err != nil {
		// All prior rows spilled cleanly; keep b.handle and fall back to b.mem
		// for this row and any subsequent ones so no data is lost.
		b.verdicts = verdicts
		b.spillDisabled = true
		b.mem = []models.TestResult{next}
		if !b.warnedSpill && logger != nil {
			b.warnedSpill = true
			logger.Warn("failed to spill test result to temporary file; keeping remaining rows in memory", zap.Error(err))
		}
		return nil
	}

	b.verdicts = verdicts
	// Release the in-memory slice so GC can reclaim all spilled row bodies.
	b.mem = nil
	return nil
}

func (b *resultBucket) writeSpillRow(row models.TestResult) error {
	b.encBuf.Reset()
	rec := makeSpilledRecord(row)
	if err := b.enc.Encode(&rec); err != nil {
		return err
	}
	raw := b.encBuf.Bytes()
	if err := writeAllAt(b.handle.f, raw, b.spillBytes); err != nil {
		return err
	}
	b.spillBytes += int64(len(raw))
	b.spilledCount++
	if b.encBuf.Cap() > maxRetainedEncBuf {
		b.encBuf = bytes.Buffer{}
	}
	return nil
}

func writeAllAt(f *os.File, p []byte, off int64) error {
	for len(p) > 0 {
		n, err := f.WriteAt(p, off)
		if err != nil {
			return err
		}
		p = p[n:]
		off += int64(n)
	}
	return nil
}

type verdictReconciler struct {
	verdicts []verdictEntry
	idx      int
	byID     map[string][]models.TestStatus
}

func (vr *verdictReconciler) apply(row *models.TestResult) {
	if len(vr.verdicts) == 0 {
		return
	}
	if vr.byID == nil {
		if vr.idx < len(vr.verdicts) && vr.verdicts[vr.idx].testCaseID == row.TestCaseID {
			row.Status = vr.verdicts[vr.idx].status
			vr.idx++
			return
		}
		// Order or length diverged from insertion order; index remaining
		// synced verdicts by TestCaseID while preserving per-ID order.
		vr.byID = make(map[string][]models.TestStatus, len(vr.verdicts)-vr.idx)
		for _, v := range vr.verdicts[vr.idx:] {
			vr.byID[v.testCaseID] = append(vr.byID[v.testCaseID], v.status)
		}
	}
	if q := vr.byID[row.TestCaseID]; len(q) > 0 {
		row.Status = q[0]
		vr.byID[row.TestCaseID] = q[1:]
	}
}

func applyVerdictsToRows(rows []models.TestResult, verdicts []verdictEntry) {
	vr := verdictReconciler{verdicts: verdicts}
	for i := range rows {
		vr.apply(&rows[i])
	}
}

func (b *resultBucket) verdictIDs() (failedIDs, passedIDs []string) {
	failedIDs = make([]string, 0)
	passedIDs = make([]string, 0)
	if b.handle == nil && !b.verdictsSynced {
		for i := range b.mem {
			switch b.mem[i].Status {
			case models.TestStatusFailed:
				failedIDs = append(failedIDs, b.mem[i].TestCaseID)
			case models.TestStatusPassed:
				passedIDs = append(passedIDs, b.mem[i].TestCaseID)
			}
		}
		return failedIDs, passedIDs
	}
	for _, v := range b.verdicts {
		switch v.status {
		case models.TestStatusFailed:
			failedIDs = append(failedIDs, v.testCaseID)
		case models.TestStatusPassed:
			passedIDs = append(passedIDs, v.testCaseID)
		}
	}
	return failedIDs, passedIDs
}

func (b *resultBucket) mustPassVerdicts() (failedIDs, passedIDs, deletableIDs, unsentIDs []string) {
	failedIDs = make([]string, 0)
	passedIDs = make([]string, 0)
	deletableIDs = make([]string, 0)
	unsentIDs = make([]string, 0)
	if b.handle == nil && !b.verdictsSynced {
		for i := range b.mem {
			switch b.mem[i].Status {
			case models.TestStatusFailed:
				failedIDs = append(failedIDs, b.mem[i].TestCaseID)
				if isUnsentTestResult(&b.mem[i]) {
					unsentIDs = append(unsentIDs, b.mem[i].TestCaseID)
				} else {
					deletableIDs = append(deletableIDs, b.mem[i].TestCaseID)
				}
			case models.TestStatusPassed:
				passedIDs = append(passedIDs, b.mem[i].TestCaseID)
			}
		}
		return failedIDs, passedIDs, deletableIDs, unsentIDs
	}
	for _, v := range b.verdicts {
		switch v.status {
		case models.TestStatusFailed:
			failedIDs = append(failedIDs, v.testCaseID)
			if v.unsent {
				unsentIDs = append(unsentIDs, v.testCaseID)
			} else {
				deletableIDs = append(deletableIDs, v.testCaseID)
			}
		case models.TestStatusPassed:
			passedIDs = append(passedIDs, v.testCaseID)
		}
	}
	return failedIDs, passedIDs, deletableIDs, unsentIDs
}

func (b *resultBucket) updateVerdictsFromResults(results []models.TestResult) {
	verdicts := make([]verdictEntry, len(results))
	for i := range results {
		verdicts[i] = verdictEntry{
			testCaseID: results[i].TestCaseID,
			status:     results[i].Status,
			unsent:     isUnsentTestResult(&results[i]),
		}
	}
	b.verdicts = verdicts
	b.verdictsSynced = true
	if b.handle == nil {
		applyVerdictsToRows(b.mem, verdicts)
	}
}

func (b *resultBucket) close() error {
	var err error
	if b.handle != nil {
		err = b.handle.release()
		b.handle = nil
	}
	b.enc = nil
	b.encBuf = bytes.Buffer{}
	b.mem = nil
	b.verdicts = nil
	b.verdictsSynced = false
	b.count = 0
	b.spilledCount = 0
	b.spillBytes = 0
	b.estBytes = 0
	return err
}

// bucketSnapshot is a lock-free view of a resultBucket's rows at a point in
// time. Callers must call release() when finished.
type bucketSnapshot struct {
	handle       *spillHandle
	spillBytes   int64
	spilledCount int
	mem          []models.TestResult
	totalCount   int
	verdicts     []verdictEntry
}

func (b *resultBucket) snapshot() *bucketSnapshot {
	snap := &bucketSnapshot{
		handle:       b.handle,
		spillBytes:   b.spillBytes,
		spilledCount: b.spilledCount,
		totalCount:   b.count,
	}
	if b.handle != nil {
		b.handle.retain()
	}
	if len(b.mem) > 0 {
		snap.mem = make([]models.TestResult, len(b.mem))
		copy(snap.mem, b.mem)
	}
	if b.verdictsSynced && len(b.verdicts) > 0 {
		snap.verdicts = make([]verdictEntry, len(b.verdicts))
		copy(snap.verdicts, b.verdicts)
	}
	return snap
}

func (s *bucketSnapshot) release() {
	if s == nil {
		return
	}
	if s.handle != nil {
		_ = s.handle.release()
		s.handle = nil
	}
	s.mem = nil
	s.verdicts = nil
}

func (s *bucketSnapshot) rangeRows(ctx context.Context, fn func(*models.TestResult) error) error {
	if s == nil {
		return nil
	}
	vr := verdictReconciler{verdicts: s.verdicts}
	if s.handle != nil && s.spilledCount > 0 && s.spillBytes > 0 {
		sr := io.NewSectionReader(s.handle.f, 0, s.spillBytes)
		dec := gob.NewDecoder(bufio.NewReaderSize(sr, readBufferSize))
		for i := 0; i < s.spilledCount; i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rec spilledRecord
			if err := dec.Decode(&rec); err != nil {
				return fmt.Errorf("%s failed to decode spilled test result: %w", utils.Emoji, err)
			}
			rec.restoreNonNil()
			vr.apply(&rec.Result)
			if err := fn(&rec.Result); err != nil {
				if errors.Is(err, ErrStopIteration) {
					return nil
				}
				return err
			}
		}
	}
	for i := range s.mem {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := s.mem[i]
		vr.apply(&row)
		if err := fn(&row); err != nil {
			if errors.Is(err, ErrStopIteration) {
				return nil
			}
			return err
		}
	}
	return nil
}

// RangeTestCaseResults streams every stored TestResult for (testRunID,
// testSetID) one row at a time without materializing the full slice in memory.
// Returning ErrStopIteration from fn stops iteration cleanly with a nil error.
func (fe *TestReport) RangeTestCaseResults(ctx context.Context, testRunID string, testSetID string, fn func(*models.TestResult) error) error {
	if fn == nil {
		return nil
	}
	fe.m.Lock()
	testRun, ok := fe.tests[testRunID]
	if !ok {
		fe.m.Unlock()
		return fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		fe.m.Unlock()
		return fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	snap := bucket.snapshot()
	fe.m.Unlock()
	defer snap.release()

	return snap.rangeRows(ctx, fn)
}

// GetTestCaseVerdictIDs returns the failed and passed test case IDs for
// (testRunID, testSetID) without reading spilled bodies or materializing full
// TestResult rows.
func (fe *TestReport) GetTestCaseVerdictIDs(_ context.Context, testRunID string, testSetID string) (failedIDs []string, passedIDs []string, err error) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil, nil, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return nil, nil, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	failedIDs, passedIDs = bucket.verdictIDs()
	return failedIDs, passedIDs, nil
}

// GetTestCaseMustPassVerdicts returns the post-hook failed, passed, deletable,
// and unsent test case IDs for (testRunID, testSetID) without reading spilled
// payloads or materializing full TestResult rows.
func (fe *TestReport) GetTestCaseMustPassVerdicts(_ context.Context, testRunID string, testSetID string) (failedIDs []string, passedIDs []string, deletableIDs []string, unsentIDs []string, err error) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	failedIDs, passedIDs, deletableIDs, unsentIDs = bucket.mustPassVerdicts()
	return failedIDs, passedIDs, deletableIDs, unsentIDs, nil
}

// IsTestSetSpilled reports whether (testRunID, testSetID)'s stored results
// have spilled to a temporary file.
func (fe *TestReport) IsTestSetSpilled(testRunID string, testSetID string) bool {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return false
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return false
	}
	return bucket.spilled()
}

// Close closes and removes any open temporary spill files held by TestReport.
func (fe *TestReport) Close() error {
	fe.m.Lock()
	defer fe.m.Unlock()

	var firstErr error
	for runID, sets := range fe.tests {
		for setID, bucket := range sets {
			if err := bucket.close(); err != nil && firstErr == nil {
				firstErr = err
			}
			delete(sets, setID)
		}
		delete(fe.tests, runID)
	}
	return firstErr
}

func (fe *TestReport) snapshotNonEmptyBucket(testRunID, testSetID string) (*bucketSnapshot, bool) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil, false
	}
	bucket, ok := testRun[testSetID]
	if !ok || bucket.count == 0 {
		return nil, false
	}
	return bucket.snapshot(), true
}

func (fe *TestReport) syncBucketVerdicts(testRunID, testSetID string, results []models.TestResult) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return
	}
	bucket.updateVerdictsFromResults(results)
}

func writeReportStreamFromBucket(ctx context.Context, w io.Writer, format yaml.Format, testReport *models.TestReport, snap *bucketSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	head := *testReport
	head.Tests = nil
	sanitizeHeadForYAML(&head)

	if format == yaml.FormatJSON {
		return writeReportStreamJSONFromBucket(ctx, w, &head, snap)
	}
	return writeReportStreamYAMLFromBucket(ctx, w, format == yaml.FormatYAML, &head, snap)
}

func writeReportStreamYAMLFromBucket(ctx context.Context, w io.Writer, withVersionComment bool, head *models.TestReport, snap *bucketSnapshot) error {
	headBytes, err := yamlLib.Marshal(head)
	if err != nil {
		return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, err.Error())
	}
	before, after := splitReportYAMLAtTestSet(headBytes)

	if withVersionComment {
		if _, err := io.WriteString(w, utils.GetVersionAsComment()); err != nil {
			return err
		}
	}
	if len(before) > 0 {
		if _, err := w.Write(before); err != nil {
			return err
		}
	}
	if snap.totalCount > 0 {
		if _, err := io.WriteString(w, "tests:\n"); err != nil {
			return err
		}
		var itemWrap singleTestYAML
		const testsPrefix = "tests:\n"
		if err := snap.rangeRows(ctx, func(tc *models.TestResult) error {
			itemWrap.Tests[0] = sanitizeTestForYAML(*tc)
			one, merr := yamlLib.Marshal(&itemWrap)
			if merr != nil {
				return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, merr.Error())
			}
			if !bytes.HasPrefix(one, []byte(testsPrefix)) {
				return fmt.Errorf("%s failed to marshal report test item: unexpected YAML header", utils.Emoji)
			}
			_, werr := w.Write(one[len(testsPrefix):])
			return werr
		}); err != nil {
			return err
		}
	}
	if len(after) > 0 {
		if _, err := w.Write(after); err != nil {
			return err
		}
	}
	return nil
}

func writeReportStreamJSONFromBucket(ctx context.Context, w io.Writer, head *models.TestReport, snap *bucketSnapshot) error {
	headBytes, err := json.MarshalIndent(head, "", "  ")
	if err != nil {
		return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, err.Error())
	}
	const testsNullMarker = "\n  \"tests\": null,\n"
	idx := bytes.Index(headBytes, []byte(testsNullMarker))
	if idx < 0 {
		return fmt.Errorf("%s failed to locate tests field in marshaled JSON report head", utils.Emoji)
	}
	before := headBytes[:idx+1]
	after := headBytes[idx+len(testsNullMarker):]
	if snap.totalCount == 0 {
		if _, err := w.Write(before); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "  \"tests\": [],\n"); err != nil {
			return err
		}
		_, err = w.Write(after)
		return err
	}
	if _, err := w.Write(before); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "  \"tests\": [\n"); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("    ", "  ")
	const maxRetainedJSONBuf = 1 << 20
	seen := 0
	if err := snap.rangeRows(ctx, func(tc *models.TestResult) error {
		item := sanitizeTestForYAML(*tc)
		buf.Reset()
		buf.WriteString("    ")
		if merr := enc.Encode(&item); merr != nil {
			return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, merr.Error())
		}
		b := buf.Bytes()
		if len(b) > 0 && b[len(b)-1] == '\n' {
			b = b[:len(b)-1]
		}
		if _, werr := w.Write(b); werr != nil {
			return werr
		}
		seen++
		if seen < snap.totalCount {
			if _, werr := io.WriteString(w, ",\n"); werr != nil {
				return werr
			}
		} else {
			if _, werr := io.WriteString(w, "\n"); werr != nil {
				return werr
			}
		}
		if buf.Cap() > maxRetainedJSONBuf {
			buf = bytes.Buffer{}
			enc = json.NewEncoder(&buf)
			enc.SetIndent("    ", "  ")
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "  ],\n"); err != nil {
		return err
	}
	_, err = w.Write(after)
	return err
}

func estimateStringMapBytes(m map[string]string) int64 {
	var n int64
	for k, v := range m {
		n += 32 + int64(len(k)+len(v))
	}
	return n
}

func estimateUnmatchedCallsBytes(calls []models.UnmatchedCall) int64 {
	var n int64
	for i := range calls {
		c := &calls[i]
		n += 256 + int64(len(c.Protocol)+len(c.ActualSummary)+len(c.Destination)+len(c.ClosestMock)+
			len(c.Diff)+len(c.NextSteps)+len(c.ClosestMockReq)+len(c.ReceivedReq))
		for _, fd := range c.FieldDiffs {
			n += 64 + int64(len(fd.Path)+len(fd.Kind)+len(fd.Expected)+len(fd.Actual))
		}
	}
	return n
}

func estimateTestResultBytes(r *models.TestResult) int64 {
	var n int64 = 1024
	n += int64(len(r.Name) + len(r.TestCasePath) + len(r.MockPath) + len(r.TestCaseID) + len(r.TimeTaken) + len(r.SkipReason))
	n += int64(len(r.Req.URL) + len(r.Req.Body) + len(r.Req.BodyRaw) + len(r.Req.Binary) + len(r.Req.BodyRef.Path))
	n += estimateStringMapBytes(r.Req.Header)
	n += estimateStringMapBytes(r.Req.URLParams)
	for i := range r.Req.Form {
		f := &r.Req.Form[i]
		n += 64 + int64(len(f.Key))
		for _, v := range f.Values {
			n += int64(len(v))
		}
		for _, p := range f.Paths {
			n += int64(len(p))
		}
		for _, raw := range f.FileContents {
			n += int64(len(raw))
		}
	}
	n += int64(len(r.Res.Body) + len(r.Res.BodyRaw) + len(r.Res.Binary) + len(r.Res.StatusMessage))
	n += estimateStringMapBytes(r.Res.Header)
	for i := range r.Res.StreamBody {
		for _, df := range r.Res.StreamBody[i].Data {
			n += 32 + int64(len(df.Key)+len(df.Value))
		}
	}
	n += int64(len(r.GrpcReq.Body.DecodedData) + len(r.GrpcRes.Body.DecodedData))
	for i := range r.GrpcReq.AdditionalMessages {
		n += int64(len(r.GrpcReq.AdditionalMessages[i].DecodedData))
	}
	for i := range r.GrpcRes.AdditionalMessages {
		n += int64(len(r.GrpcRes.AdditionalMessages[i].DecodedData))
	}
	n += estimateStringMapBytes(r.GrpcReq.Headers.PseudoHeaders)
	n += estimateStringMapBytes(r.GrpcReq.Headers.OrdinaryHeaders)
	n += estimateStringMapBytes(r.GrpcRes.Headers.PseudoHeaders)
	n += estimateStringMapBytes(r.GrpcRes.Headers.OrdinaryHeaders)
	for k, vals := range r.Noise {
		n += 32 + int64(len(k))
		for _, v := range vals {
			n += 16 + int64(len(v))
		}
	}
	for i := range r.Result.BodyResult {
		br := &r.Result.BodyResult[i]
		n += 96 + int64(len(br.Expected)+len(br.Actual))
	}
	for i := range r.Result.HeadersResult {
		hr := &r.Result.HeadersResult[i]
		n += 64 + int64(len(hr.Expected.Key)+len(hr.Actual.Key))
		for _, v := range hr.Expected.Value {
			n += 16 + int64(len(v))
		}
		for _, v := range hr.Actual.Value {
			n += 16 + int64(len(v))
		}
	}
	for i := range r.Result.TrailerResult {
		tr := &r.Result.TrailerResult[i]
		n += 64 + int64(len(tr.Expected.Key)+len(tr.Actual.Key))
		for _, v := range tr.Expected.Value {
			n += 16 + int64(len(v))
		}
		for _, v := range tr.Actual.Value {
			n += 16 + int64(len(v))
		}
	}
	for i := range r.Result.DepResult {
		dr := &r.Result.DepResult[i]
		n += 64 + int64(len(dr.Name)+len(dr.Type))
		for _, dm := range dr.Meta {
			n += 64 + int64(len(dm.Key)+len(dm.Expected)+len(dm.Actual))
		}
	}
	n += estimateUnmatchedCallsBytes(r.FailureInfo.UnmatchedCalls)
	n += estimateUnmatchedCallsBytes(r.Answers)
	for i := range r.FailureInfo.MatchedCalls {
		mc := &r.FailureInfo.MatchedCalls[i]
		n += 64 + int64(len(mc.MockName)+len(mc.Protocol)+len(mc.Summary))
	}
	return n
}
