package generic

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type sharedWriteScanKeptMockDB struct {
	integrations.MockMemDb
	mu           sync.RWMutex
	filtered     []*models.Mock
	unfiltered   []*models.Mock
	bgNames      map[string]bool
	usedNames    map[string]bool
	claimedOnce  map[string]bool
	spentBg      []*models.Mock
	sched        *models.WindowSchedule
	curPause     int
	outsideView  bool
	beforeFirst  bool
	recGen       uint64
	stageEpoch   uint64
	stageGen     uint64
	outsideRev   uint64
	structOutRev uint64
	kept         sync.Map
	restageMu    sync.Mutex
	restageHooks map[any]func()
	exactServing bool
	testName     string
	windowActive bool
}

var (
	_ integrations.MockMemDb          = (*sharedWriteScanKeptMockDB)(nil)
	_ integrations.RunPlacer          = (*sharedWriteScanKeptMockDB)(nil)
	_ integrations.StagingGenerations = (*sharedWriteScanKeptMockDB)(nil)
	_ integrations.ParserKeep         = (*sharedWriteScanKeptMockDB)(nil)
)

func newSharedWriteScanKeptMockDB(
	filtered []*models.Mock,
	unfiltered []*models.Mock,
	bgNames map[string]bool,
	sched *models.WindowSchedule,
	curPause int,
	outsideView bool,
) *sharedWriteScanKeptMockDB {
	return &sharedWriteScanKeptMockDB{
		filtered:     filtered,
		unfiltered:   unfiltered,
		bgNames:      bgNames,
		usedNames:    make(map[string]bool),
		claimedOnce:  make(map[string]bool),
		sched:        sched,
		curPause:     curPause,
		outsideView:  outsideView,
		recGen:       1,
		stageEpoch:   1,
		stageGen:     1,
		outsideRev:   1,
		structOutRev: 1,
		restageHooks: make(map[any]func()),
		exactServing: true,
		testName:     "test-2",
		windowActive: !outsideView,
	}
}

func (db *sharedWriteScanKeptMockDB) DynamicValKnownValue(string) bool    { return false }
func (db *sharedWriteScanKeptMockDB) DynamicValRecordedValue(string) bool { return false }

func (db *sharedWriteScanKeptMockDB) GetFilteredMocks() ([]*models.Mock, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	out := make([]*models.Mock, len(db.filtered))
	copy(out, db.filtered)
	return out, nil
}

func (db *sharedWriteScanKeptMockDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	out := make([]*models.Mock, len(db.unfiltered))
	copy(out, db.unfiltered)
	return out, nil
}

func (db *sharedWriteScanKeptMockDB) GetSessionMocks() ([]*models.Mock, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	out := make([]*models.Mock, 0, len(db.filtered)+len(db.unfiltered))
	out = append(out, db.filtered...)
	out = append(out, db.unfiltered...)
	return out, nil
}

func (db *sharedWriteScanKeptMockDB) UpdateUnFilteredMock(old, new *models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if old == nil {
		return false
	}
	if db.usedNames[old.Name] {
		return false
	}
	db.usedNames[old.Name] = true
	db.stageGen++
	db.outsideRev++
	if db.bgNames[old.Name] {
		db.spentBg = append(db.spentBg, old)
	}
	return true
}

func (db *sharedWriteScanKeptMockDB) DeleteFilteredMock(mock models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.usedNames[mock.Name] {
		return false
	}
	db.usedNames[mock.Name] = true
	db.stageGen++
	return true
}

func (db *sharedWriteScanKeptMockDB) DeleteUnFilteredMock(mock models.Mock) bool {
	return db.UpdateUnFilteredMock(&mock, &mock)
}
func (db *sharedWriteScanKeptMockDB) MarkMockAsUsed(mock models.Mock) bool {
	return db.UpdateUnFilteredMock(&mock, &mock)
}
func (db *sharedWriteScanKeptMockDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return db.GetFilteredMocks()
}
func (db *sharedWriteScanKeptMockDB) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	return db.GetFilteredMocks()
}
func (db *sharedWriteScanKeptMockDB) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (db *sharedWriteScanKeptMockDB) SetCurrentTestWindow(start, end time.Time) {}
func (db *sharedWriteScanKeptMockDB) HasFirstTestFired() bool {
	return !db.beforeFirst
}
func (db *sharedWriteScanKeptMockDB) FirstTestWindowStart() time.Time {
	if db.beforeFirst || db.sched == nil || db.sched.Len() == 0 {
		return time.Time{}
	}
	return db.sched.Window(0).Start
}
func (db *sharedWriteScanKeptMockDB) WindowSnapshot() models.WindowSnapshot {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return models.WindowSnapshot{
		Active:         db.windowActive,
		FirstTestFired: !db.beforeFirst,
	}
}

func (db *sharedWriteScanKeptMockDB) GetMySQLCountsTotal() (int, int, int) { return 0, 0, 0 }
func (db *sharedWriteScanKeptMockDB) ClaimOnce(key string) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.claimedOnce[key] {
		return false
	}
	db.claimedOnce[key] = true
	return true
}
func (db *sharedWriteScanKeptMockDB) IsTestWindowActive() bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.windowActive
}
func (db *sharedWriteScanKeptMockDB) ExactServing() bool                  { return db.exactServing }
func (db *sharedWriteScanKeptMockDB) OutsideTestView() (bool, bool)       { return db.outsideView, true }
func (db *sharedWriteScanKeptMockDB) BeforeFirstTest() bool               { return db.beforeFirst }
func (db *sharedWriteScanKeptMockDB) RecordedSetGen() uint64              { return db.recGen }
func (db *sharedWriteScanKeptMockDB) StagingEpoch() uint64                { return db.stageEpoch }
func (db *sharedWriteScanKeptMockDB) StructuralStagingGeneration() uint64 { return db.stageEpoch }
func (db *sharedWriteScanKeptMockDB) StagingGeneration() uint64 {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.stageGen
}
func (db *sharedWriteScanKeptMockDB) StagingGenerationByKind(models.Kind) uint64 {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.stageGen
}
func (db *sharedWriteScanKeptMockDB) MockSpent(name string) bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.usedNames[name]
}
func (db *sharedWriteScanKeptMockDB) RunPlace() models.RunPlace {
	db.mu.RLock()
	defer db.mu.RUnlock()
	var reached int
	setEnd := false
	if db.sched != nil && db.sched.Len() > 0 {
		if db.curPause <= 0 {
			reached = 0
		} else if db.curPause >= db.sched.Len() && db.outsideView {
			setEnd = true
			reached = models.RunEnd(db.sched.Len() - 1)
		} else if db.outsideView {
			reached = models.RunEnd(db.curPause - 1)
		} else {
			reached = models.RunOpen(db.curPause)
		}
	}
	return models.RunPlace{
		Windows: db.sched,
		Reached: reached,
		SetEnd:  setEnd,
		Staging: db.stageEpoch,
	}
}
func (db *sharedWriteScanKeptMockDB) RunPlaceChanged() <-chan struct{} { return nil }
func (db *sharedWriteScanKeptMockDB) IdleUntilRunPlaceChanges(_ <-chan struct{}, mark func() (release func())) (func(), bool) {
	if mark != nil {
		return mark(), true
	}
	return func() {}, true
}
func (db *sharedWriteScanKeptMockDB) OpenTestRecordings() []*models.Mock { return nil }
func (db *sharedWriteScanKeptMockDB) ClaimHold(string) bool              { return true }
func (db *sharedWriteScanKeptMockDB) OutsidePoolRevision(models.Kind) uint64 {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.outsideRev
}
func (db *sharedWriteScanKeptMockDB) OutsidePoolStructuralRevision(models.Kind) uint64 {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.structOutRev
}
func (db *sharedWriteScanKeptMockDB) InBackground(name string) bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.bgNames[name]
}
func (db *sharedWriteScanKeptMockDB) IsOutsideEveryTestRecording(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.bgNames[mk.Name]
}
func (db *sharedWriteScanKeptMockDB) IsOutsidePoolUsed(name string) bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.usedNames[name]
}
func (db *sharedWriteScanKeptMockDB) SpentBackground(models.Kind) []*models.Mock {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if len(db.spentBg) == 0 {
		return nil
	}
	out := make([]*models.Mock, len(db.spentBg))
	copy(out, db.spentBg)
	return out
}
func (db *sharedWriteScanKeptMockDB) CurrentPauseIndex() (int, *models.WindowSchedule) {
	return db.curPause, db.sched
}
func (db *sharedWriteScanKeptMockDB) RecordedWindowSchedule() *models.WindowSchedule {
	return db.sched
}
func (db *sharedWriteScanKeptMockDB) Keep(slot any, init func() any) (any, bool) {
	if v, ok := db.kept.Load(slot); ok {
		return v, true
	}
	val := init()
	actual, _ := db.kept.LoadOrStore(slot, val)
	return actual, true
}
func (db *sharedWriteScanKeptMockDB) WhenRestaged(slot any, fn func()) {
	db.restageMu.Lock()
	db.restageHooks[slot] = fn
	db.restageMu.Unlock()
}
func (db *sharedWriteScanKeptMockDB) triggerRestage() {
	db.mu.Lock()
	db.stageEpoch++
	db.stageGen++
	db.mu.Unlock()
	db.restageMu.Lock()
	hooks := make([]func(), 0, len(db.restageHooks))
	for _, fn := range db.restageHooks {
		hooks = append(hooks, fn)
	}
	db.restageMu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}
func (db *sharedWriteScanKeptMockDB) SequenceView() (string, int) {
	return db.testName, 1
}

func makePlainLineGenericMock(name string, req, resp string, at time.Time, filtered bool) *models.Mock {
	lifetime := models.MetadataLifetimeSession
	if filtered {
		lifetime = models.MetadataLifetimePerTest
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: lifetime,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: models.String, Data: req},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: models.String, Data: resp},
					},
				},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: filtered,
		},
	}
}

func makeBinaryGenericMock(name string, req, resp []byte, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)},
					},
				},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
}

func buildSharedScanTDSBatch(sql string) []byte {
	// TDS 0x01 SQL_BATCH packet with UTF-16LE SQL text (no ALL_HEADERS).
	body := make([]byte, 0, len(sql)*2)
	for i := 0; i < len(sql); i++ {
		body = append(body, sql[i], 0x00)
	}
	pktLen := 8 + len(body)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x01
	pkt[1] = 0x01
	pkt[2] = byte(pktLen >> 8)
	pkt[3] = byte(pktLen)
	pkt[6] = 0x01
	copy(pkt[8:], body)
	return pkt
}

func buildSharedScanTDSTabularData(payload string) []byte {
	// TDS 0x04 Tabular Result packet carrying a COLMETADATA (0x81) + ROW (0xD1)
	// data payload (not receipt-only).
	body := append([]byte{0x81, 0x01, 0x00, 0xD1}, []byte(payload)...)
	pktLen := 8 + len(body)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x04
	pkt[1] = 0x01
	pkt[2] = byte(pktLen >> 8)
	pkt[3] = byte(pktLen)
	pkt[4] = 0x00
	pkt[5] = 0x35
	pkt[6] = 0x01
	pkt[7] = 0x00
	copy(pkt[8:], body)
	return pkt
}

func buildTDSReceiptDoneOnlyResp() []byte {
	// TDS 0x04 Tabular Result packet carrying only a single DONE (0xFD) token
	// with status=0x0010 (DONE_COUNT), curCmd=0x00C3 (INSERT), rowCount=1.
	body := []byte{
		0xFD,
		0x10, 0x00,
		0xC3, 0x00,
		0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	pktLen := 8 + len(body)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x04
	pkt[1] = 0x01
	pkt[2] = byte(pktLen >> 8)
	pkt[3] = byte(pktLen)
	pkt[4] = 0x00
	pkt[5] = 0x35
	pkt[6] = 0x01
	pkt[7] = 0x00
	copy(pkt[8:], body)
	return pkt
}

func TestOpenTestGenericWriteRefusal_200ConcurrentCallers_SharedShapeScanOnce(t *testing.T) {
	// Bypass only the ShapeBucketIndex fast path so this test exercises the
	// RunSharedPreparedShapeScan fallback path directly.
	shapeBucketBypassForTest.Store(true)
	defer shapeBucketBypassForTest.Store(false)

	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})

	ownMocks := make([]*models.Mock, 0, 5)
	for i := 0; i < 5; i++ {
		m := makePlainLineGenericMock(
			fmt.Sprintf("own-t2-%d", i),
			fmt.Sprintf("READ own %d\n", 1000001+i),
			fmt.Sprintf("own-%d\n", 1000001+i),
			t0.Add(31*time.Second+time.Duration(i)*time.Millisecond),
			true,
		)
		ownMocks = append(ownMocks, m)
	}

	const nPerKind = 6003
	bgMocks := make([]*models.Mock, 0, nPerKind*2)
	bgNames := make(map[string]bool, nPerKind*2)
	for i := 0; i < nPerKind; i++ {
		at := t0.Add(12*time.Second + time.Duration(i)*time.Microsecond)
		rm := makePlainLineGenericMock(fmt.Sprintf("gap-read-%d", i), "READ own 1500001\n", "own-1500001\n", at, false)
		wm := makePlainLineGenericMock(fmt.Sprintf("gap-write-%d", i), "WRITE log 1600001\n", "wrote-1600001\n", at.Add(500*time.Nanosecond), false)
		bgMocks = append(bgMocks, rm, wm)
		bgNames[rm.Name] = true
		bgNames[wm.Name] = true
	}

	db := newSharedWriteScanKeptMockDB(ownMocks, bgMocks, bgNames, sched, 1, false)
	logger := zap.NewNop()
	mode := resolveGenericCallMode(db)

	resetGenericSharedOutsideWriteScanStats()
	beforeMismatchScans := genericMismatchReportScanCount()
	beforeMismatchHits := genericMismatchReportCacheHitCount()

	const callers = 200
	var answered atomic.Int64
	var wg sync.WaitGroup
	startGate := make(chan struct{})
	tStart := time.Now()
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startGate
			req := [][]byte{[]byte(fmt.Sprintf("WRITE log %d\n", 8900100+id))}
			pt := newPrefixTrackerFromMode(db, mode)
			_ = pt.hasShorterMatchingFirstByte(len(req[0]), req[0][0])
			ok, _, err := fuzzyMatchWithMode(context.Background(), logger, req, db, mode)
			if err != nil {
				t.Errorf("caller %d unexpected err: %v", id, err)
				return
			}
			if ok {
				answered.Add(1)
				return
			}
			_ = buildGenericMismatchReportWithMode(context.Background(), req, db, nil, mode)
		}(i)
	}
	close(startGate)
	wg.Wait()
	elapsed := time.Since(tStart)

	if got := answered.Load(); got != 0 {
		t.Fatalf("answered = %d, want 0/200 (never-recorded open-test writes must be refused)", got)
	}
	for _, om := range ownMocks {
		if db.IsOutsidePoolUsed(om.Name) {
			t.Fatalf("open test own recording %q was consumed by refused write", om.Name)
		}
	}
	builds, hits := genericSharedOutsideWriteScanStats()
	if builds != 1 {
		t.Fatalf("RunSharedPreparedShapeScan builds = %d, want exactly 1 across 200 concurrent callers", builds)
	}
	if hits < callers-1 {
		t.Fatalf("RunSharedPreparedShapeScan hits = %d, want >= %d", hits, callers-1)
	}
	mismatchScans := genericMismatchReportScanCount() - beforeMismatchScans
	mismatchHits := genericMismatchReportCacheHitCount() - beforeMismatchHits
	if mismatchScans != 1 || mismatchHits < callers-1 {
		t.Fatalf("mismatch report scans=%d hits=%d, want scans=1 hits>=%d", mismatchScans, mismatchHits, callers-1)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("200 concurrent open-test write refusals over 12006 bg mocks took %v, want <5s", elapsed)
	}
	t.Logf("OPEN_WRITE_200_SHARED_SCAN: wall=%v builds=%d hits=%d mismatch_scans=%d mismatch_hits=%d answered=0/200",
		elapsed, builds, hits, mismatchScans, mismatchHits)
}

func TestOpenTestSharedWriteScan_FullPathParity_FastEqualsFull(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})
	logger := zap.NewNop()

	runBoth := func(t *testing.T, name string, buildDB func() *sharedWriteScanKeptMockDB, req []byte) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			dbFast := buildDB()
			dbFull := buildDB()

			resetGenericSharedOutsideWriteScanStats()
			okFast, respFast, errFast := fuzzyMatchWithMode(context.Background(), logger, [][]byte{req}, dbFast, resolveGenericCallMode(dbFast))
			buildsFast, _ := genericSharedOutsideWriteScanStats()

			restore := withGenericDisableSharedWriteScan(true)
			okFull, respFull, errFull := fuzzyMatchWithMode(context.Background(), logger, [][]byte{req}, dbFull, resolveGenericCallMode(dbFull))
			restore()

			if (errFast != nil) != (errFull != nil) {
				t.Fatalf("err mismatch: fast=%v full=%v", errFast, errFull)
			}
			if okFast != okFull {
				t.Fatalf("matched mismatch: fast=%v full=%v", okFast, okFull)
			}
			if okFast {
				if len(respFast) != len(respFull) || len(respFast[0].Message) != len(respFull[0].Message) ||
					respFast[0].Message[0].Data != respFull[0].Message[0].Data {
					t.Fatalf("response mismatch: fast=%+v full=%+v", respFast, respFull)
				}
			}
			if buildsFast < 1 {
				t.Fatalf("expected shared scan build >= 1 on fast path, got %d", buildsFast)
			}
			dbFast.mu.RLock()
			dbFull.mu.RLock()
			if len(dbFast.usedNames) != len(dbFull.usedNames) {
				t.Fatalf("usedNames len mismatch: fast=%v full=%v", dbFast.usedNames, dbFull.usedNames)
			}
			for k, v := range dbFast.usedNames {
				if dbFull.usedNames[k] != v {
					t.Fatalf("usedNames[%q] mismatch: fast=%v full=%v", k, v, dbFull.usedNames[k])
				}
			}
			dbFull.mu.RUnlock()
			dbFast.mu.RUnlock()
		})
	}

	runBoth(t, "open_test_refused_plaintext_write_with_own_unused", func() *sharedWriteScanKeptMockDB {
		own := []*models.Mock{
			makePlainLineGenericMock("own-1", "READ own 1000001\n", "own-1000001\n", t0.Add(31*time.Second), true),
			makePlainLineGenericMock("own-2", "READ own 1000002\n", "own-1000002\n", t0.Add(32*time.Second), true),
		}
		bg := []*models.Mock{
			makePlainLineGenericMock("bg-r1", "READ own 1500001\n", "own-1500001\n", t0.Add(12*time.Second), false),
			makePlainLineGenericMock("bg-w1", "WRITE log 1600001\n", "wrote-1600001\n", t0.Add(13*time.Second), false),
			makePlainLineGenericMock("bg-w2", "WRITE log 1600001\n", "wrote-1600001\n", t0.Add(14*time.Second), false),
		}
		return newSharedWriteScanKeptMockDB(own, bg, map[string]bool{"bg-r1": true, "bg-w1": true, "bg-w2": true}, sched, 1, false)
	}, []byte("WRITE log 8900101\n"))

	tdsInsert := buildSharedScanTDSBatch("INSERT INTO events (id, payload) VALUES (1600001, 'a')")
	tdsLive := buildSharedScanTDSBatch("INSERT INTO events (id, payload) VALUES (8900101, 'b')")
	tdsReceipt := buildTDSReceiptDoneOnlyResp()
	runBoth(t, "open_test_mssql_receipt_write_served", func() *sharedWriteScanKeptMockDB {
		own := []*models.Mock{
			makePlainLineGenericMock("own-1", "READ own 1000001\n", "own-1000001\n", t0.Add(31*time.Second), true),
		}
		bg := []*models.Mock{
			makeBinaryGenericMock("tds-ins-1", tdsInsert, tdsReceipt, t0.Add(12*time.Second)),
			makeBinaryGenericMock("tds-ins-2", tdsInsert, tdsReceipt, t0.Add(13*time.Second)),
		}
		return newSharedWriteScanKeptMockDB(own, bg, map[string]bool{"tds-ins-1": true, "tds-ins-2": true}, sched, 1, false)
	}, tdsLive)

	runBoth(t, "between_tests_multi_group_worker_isolation", func() *sharedWriteScanKeptMockDB {
		bg := []*models.Mock{
			makePlainLineGenericMock("bg-a", `{"op":"write","tenant":"alpha","id":101}`, `{"ok":true,"id":101}`, t0.Add(12*time.Second), false),
			makePlainLineGenericMock("bg-b", `{"op":"write","tenant":"beta","id":202}`, `{"ok":true,"id":202}`, t0.Add(13*time.Second), false),
		}
		return newSharedWriteScanKeptMockDB(nil, bg, map[string]bool{"bg-a": true, "bg-b": true}, sched, 1, true)
	}, []byte(`{"op":"write","tenant":"gamma","id":999}`))
}

func TestOpenTestMSSQLReceipt_200ConcurrentCallers_SingleSharedScanSurvivesServedMarks(t *testing.T) {
	prevBypass := shapeBucketBypassForTest.Swap(true)
	t.Cleanup(func() { shapeBucketBypassForTest.Store(prevBypass) })
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})
	tdsInsert := buildSharedScanTDSBatch("INSERT INTO events (id) VALUES (N'550e8400-e29b-41d4-a716-446655440000')")
	tdsReceipt := buildTDSReceiptDoneOnlyResp()

	own := []*models.Mock{
		makePlainLineGenericMock("own-1", "READ own 1000001\n", "own-1000001\n", t0.Add(31*time.Second), true),
	}
	const nBg = 600
	bg := make([]*models.Mock, 0, nBg)
	bgNames := make(map[string]bool, nBg)
	for i := 0; i < nBg; i++ {
		m := makeBinaryGenericMock(fmt.Sprintf("tds-ins-%d", i), tdsInsert, tdsReceipt, t0.Add(12*time.Second+time.Duration(i)*time.Microsecond))
		bg = append(bg, m)
		bgNames[m.Name] = true
	}
	db := newSharedWriteScanKeptMockDB(own, bg, bgNames, sched, 1, false)
	logger := zap.NewNop()
	mode := resolveGenericCallMode(db)

	resetGenericSharedOutsideWriteScanStats()
	const callers = 200
	var answered atomic.Int64
	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startGate
			req := buildSharedScanTDSBatch(fmt.Sprintf("INSERT INTO events (id) VALUES (N'7c9e6679-7425-40de-944b-a1b2c3d4%04x')", 1+id))
			ok, _, err := fuzzyMatchWithMode(context.Background(), logger, [][]byte{req}, db, mode)
			if err != nil {
				t.Errorf("caller %d err: %v", id, err)
				return
			}
			if ok {
				answered.Add(1)
			}
		}(i)
	}
	close(startGate)
	wg.Wait()

	if got := answered.Load(); got != callers {
		t.Fatalf("answered = %d, want %d/%d SQL Server receipt writes", got, callers, callers)
	}
	builds, hits := genericSharedOutsideWriteScanStats()
	if builds != 1 {
		t.Fatalf("RunSharedPreparedShapeScan builds = %d, want 1 (UseStructuralOutsideRevision must survive served marks)", builds)
	}
	if hits < callers-1 {
		t.Fatalf("RunSharedPreparedShapeScan hits = %d, want >= %d", hits, callers-1)
	}
	t.Logf("MSSQL_RECEIPT_200_SHARED_SCAN: answered=%d/200 builds=%d hits=%d", answered.Load(), builds, hits)
}

func TestBetweenTestsSingleDataAnswer_NeverRepeated_PlainTextAndAMQP(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})
	logger := zap.NewNop()

	t.Run("plain_text_single_data_write_served_once_then_refused", func(t *testing.T) {
		m := makePlainLineGenericMock("gap-w1", "WRITE log 11111111-1111-4111-8111-111111111101\n", "wrote-1600001\n", t0.Add(15*time.Second), false)
		db := newSharedWriteScanKeptMockDB(nil, []*models.Mock{m}, map[string]bool{m.Name: true}, sched, 1, true)
		mode := resolveGenericCallMode(db)

		ok1, resp1, err1 := fuzzyMatchWithMode(context.Background(), logger, [][]byte{[]byte("WRITE log 22222222-2222-4222-8222-222222222202\n")}, db, mode)
		if err1 != nil || !ok1 || len(resp1) == 0 {
			t.Fatalf("first between-tests write should use unused recording: ok=%v err=%v", ok1, err1)
		}
		ok2, resp2, err2 := fuzzyMatchWithMode(context.Background(), logger, [][]byte{[]byte("WRITE log 33333333-3333-4333-8333-333333333303\n")}, db, mode)
		if err2 != nil {
			t.Fatalf("second write err: %v", err2)
		}
		if ok2 {
			t.Fatalf("second between-tests data write must be refused (never repeat data), got resp=%+v", resp2)
		}
	})

	t.Run("plain_text_concurrent_exact_and_changed_served_exactly_once", func(t *testing.T) {
		m := makePlainLineGenericMock("gap-w1", "WRITE log 11111111-1111-4111-8111-111111111101\n", "wrote-1600001\n", t0.Add(15*time.Second), false)
		db := newSharedWriteScanKeptMockDB(nil, []*models.Mock{m}, map[string]bool{m.Name: true}, sched, 1, true)
		mode := resolveGenericCallMode(db)

		const workers = 16
		var served atomic.Int64
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-gate
				var req []byte
				if id == 0 {
					req = []byte("WRITE log 11111111-1111-4111-8111-111111111101\n")
				} else {
					req = []byte(fmt.Sprintf("WRITE log 22222222-2222-4222-8222-%012d\n", id))
				}
				ok, _, err := fuzzyMatchWithMode(context.Background(), logger, [][]byte{req}, db, mode)
				if err != nil {
					t.Errorf("worker %d err: %v", id, err)
					return
				}
				if ok {
					served.Add(1)
				}
			}(i)
		}
		close(gate)
		wg.Wait()
		if got := served.Load(); got != 1 {
			t.Fatalf("concurrent 1-exact + 15-changed between-tests data write served %d times, want 1", got)
		}
	})

	t.Run("amqp_data_answer_between_tests_never_repeated", func(t *testing.T) {
		// Non-receipt JSON/AMQP-style write response carrying application data
		// with app-minted changing timestamp field.
		m := makePlainLineGenericMock("gap-j1", `{"op":"publish","topic":"orders","ts":"2026-12-28T10:00:01Z"}`, `{"status":"accepted","order_id":"ord-1600001"}`, t0.Add(15*time.Second), false)
		db := newSharedWriteScanKeptMockDB(nil, []*models.Mock{m}, map[string]bool{m.Name: true}, sched, 1, true)
		mode := resolveGenericCallMode(db)

		ok1, _, err1 := fuzzyMatchWithMode(context.Background(), logger, [][]byte{[]byte(`{"op":"publish","topic":"orders","ts":"2026-12-28T10:00:02Z"}`)}, db, mode)
		if err1 != nil || !ok1 {
			t.Fatalf("first json data write should serve unused recording: ok=%v err=%v", ok1, err1)
		}
		ok2, resp2, err2 := fuzzyMatchWithMode(context.Background(), logger, [][]byte{[]byte(`{"op":"publish","topic":"orders","ts":"2026-12-28T10:00:03Z"}`)}, db, mode)
		if err2 != nil {
			t.Fatalf("second json write err: %v", err2)
		}
		if ok2 {
			t.Fatalf("second between-tests data answer must be refused, got %+v", resp2)
		}
	})

	t.Run("app_start_single_write_still_repeats", func(t *testing.T) {
		m := makePlainLineGenericMock("start-w1", `{"op":"publish","ts":"2026-12-28T10:00:01Z"}`, `{"status":"ready","boot_id":"b-1"}`, t0.Add(-5*time.Second), false)
		db := newSharedWriteScanKeptMockDB(nil, []*models.Mock{m}, map[string]bool{m.Name: true}, sched, 0, true)
		db.beforeFirst = true
		mode := resolveGenericCallMode(db)

		ok1, _, err1 := fuzzyMatchWithMode(context.Background(), logger, [][]byte{[]byte(`{"op":"publish","ts":"2026-12-28T10:00:02Z"}`)}, db, mode)
		if err1 != nil || !ok1 {
			t.Fatalf("first app-start write failed: ok=%v err=%v", ok1, err1)
		}
		ok2, _, err2 := fuzzyMatchWithMode(context.Background(), logger, [][]byte{[]byte(`{"op":"publish","ts":"2026-12-28T10:00:03Z"}`)}, db, mode)
		if err2 != nil || !ok2 {
			t.Fatalf("app-start repeat must remain allowed: ok=%v err=%v", ok2, err2)
		}
	})
}

func TestReceiptCacheKey_MiddleMockNonReceiptInvalidates(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	tdsInsert := buildSharedScanTDSBatch("INSERT INTO events (id) VALUES (1600001)")
	tdsReceipt := buildTDSReceiptDoneOnlyResp()
	tdsDataResp := buildSharedScanTDSTabularData("row-data-payload")

	r1 := makeBinaryGenericMock("r1", tdsInsert, tdsReceipt, t0)
	r2 := makeBinaryGenericMock("r2", tdsInsert, tdsReceipt, t0.Add(time.Second))
	r3 := makeBinaryGenericMock("r3", tdsInsert, tdsReceipt, t0.Add(2*time.Second))
	dataMid := makeBinaryGenericMock("data-mid", tdsInsert, tdsDataResp, t0.Add(time.Second))

	echo := &genericDynamicEchoState{epoch: 1}
	if !genericShapeIsReceiptOnly(echo, 1, "generic:tds:test", []*models.Mock{r1, r2, r3}) {
		t.Fatalf("expected all-receipt cohort to be receipt-only")
	}
	if genericShapeIsReceiptOnly(echo, 1, "generic:tds:test", []*models.Mock{r1, dataMid, r3}) {
		t.Fatalf("expected cohort with data-bearing middle recording (same first/last/count) NOT to hit stale receipt-only cache")
	}
}

func TestOutsideWriteClaim_RestageResetAndEpochOwnedRelease(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)},
	})
	m := makePlainLineGenericMock("w1", "WRITE log 1\n", "ok\n", t0.Add(15*time.Second), false)
	db := newSharedWriteScanKeptMockDB(nil, []*models.Mock{m}, map[string]bool{m.Name: true}, sched, 1, true)

	echo, echoEp1, _, _ := getGenericDynamicEcho(db)
	if echo == nil {
		t.Fatalf("expected echo state")
	}
	ep1 := outsideWriteClaimEpoch(db, echoEp1)
	if !echo.tryClaimOutsideWrite(ep1, m.Name) {
		t.Fatalf("first claim at ep1 should succeed")
	}
	if echo.tryClaimOutsideWrite(ep1, m.Name) {
		t.Fatalf("duplicate claim at ep1 should fail")
	}
	// Restage bumps StagingEpoch without bumping RecordedSetGen: claim must clear.
	db.triggerRestage()
	echo2, echoEp2, _, _ := getGenericDynamicEcho(db)
	ep2 := outsideWriteClaimEpoch(db, echoEp2)
	if ep2 == ep1 {
		t.Fatalf("expected new epoch after restage, got %d == %d", ep2, ep1)
	}
	if echo2.isOutsideWriteClaimed(ep2, m.Name) {
		t.Fatalf("claim from ep1 leaked across restage into ep2")
	}
	if !echo2.tryClaimOutsideWrite(ep2, m.Name) {
		t.Fatalf("claim at ep2 should succeed after restage")
	}
	// Stale release with ep1 must NOT delete ep2's active claim.
	echo2.releaseOutsideWriteClaim(ep1, m.Name)
	if !echo2.isOutsideWriteClaimed(ep2, m.Name) {
		t.Fatalf("stale release with ep1 deleted active claim owned by ep2")
	}
	echo2.releaseOutsideWriteClaim(ep2, m.Name)
	if echo2.isOutsideWriteClaimed(ep2, m.Name) {
		t.Fatalf("owner release with ep2 did not clear claim")
	}
}

func TestSharedOutsideReadBucketCanFastRefuse_MeasuredFieldAsksJudge(t *testing.T) {
	// Verify sharedOutsideReadBucketCanFastRefuse never calls a measured field
	// (such as "took" / "responseMs") DIFFERENT without asking dynamicval.
	b := &sharedOutsideReadBucket{
		exactByRawDigest:   map[[32]byte]struct{}{},
		slotKeys:           []string{"tds_took"},
		consistentSlotKeys: true,
		slotDistinctVals: []map[string]struct{}{
			{"12": {}, "15": {}},
		},
		slotAnyUUID:        []bool{false},
		slotAnyDateOrEpoch: []bool{false},
		allSameTargets:     true,
		commonTargets:      []string{"metrics"},
		sameAnswerAllOK:    false,
	}
	liveT := outsideTarget{kind: "sql", targets: []string{"metrics"}}
	baseOpts := dynamicval.Options{}

	for _, field := range []string{"took", "responseMs", "latency_ms", "duration"} {
		liveSlots := []outsideReadFilterSlot{{key: "tds_took", field: field, val: "18"}}
		if sharedOutsideReadBucketCanFastRefuse(b, []byte("SELECT * FROM metrics WHERE took = 18"), liveT, liveSlots, baseOpts) {
			t.Fatalf("sharedOutsideReadBucketCanFastRefuse must NOT fast-refuse measured field %q without shared judge", field)
		}
	}

	// Non-measured entity code judged VerdictDifferent by MatchFieldValueVerdict still fast-refuses.
	bEnt := &sharedOutsideReadBucket{
		exactByRawDigest:   map[[32]byte]struct{}{},
		slotKeys:           []string{"tds_tenant"},
		consistentSlotKeys: true,
		slotDistinctVals: []map[string]struct{}{
			{"alpha": {}, "beta": {}},
		},
		slotAnyUUID:        []bool{false},
		slotAnyDateOrEpoch: []bool{false},
		allSameTargets:     true,
		commonTargets:      []string{"orders"},
		sameAnswerAllOK:    false,
	}
	entT := outsideTarget{kind: "sql", targets: []string{"orders"}}
	entSlots := []outsideReadFilterSlot{{key: "tds_tenant", field: "tenant", val: "gamma"}}
	if !sharedOutsideReadBucketCanFastRefuse(bEnt, []byte("SELECT * FROM orders WHERE tenant = 'gamma'"), entT, entSlots, baseOpts) {
		t.Fatalf("expected VerdictDifferent entity field tenant=gamma to still fast-refuse")
	}
}

func TestSharedOutsideReadBucketCanFastRefuse_JSONCanonicalPassThrough(t *testing.T) {
	mkBucket := func(recJSONs ...string) *sharedOutsideReadBucket {
		distinct := make(map[string]struct{}, len(recJSONs))
		digests := make(map[[32]byte]struct{}, len(recJSONs))
		anyDate := false
		for _, j := range recJSONs {
			distinct[j] = struct{}{}
			hasDate, dig, valid := inspectJSONContainer(j)
			if hasDate {
				anyDate = true
			} else if valid {
				digests[dig] = struct{}{}
			}
		}
		return &sharedOutsideReadBucket{
			exactByRawDigest:       map[[32]byte]struct{}{},
			slotKeys:               []string{"tds_p1"},
			consistentSlotKeys:     true,
			slotDistinctVals:       []map[string]struct{}{distinct},
			slotAnyUUID:            []bool{false},
			slotAnyDateOrEpoch:     []bool{false},
			slotAnyJSONDateOrEpoch: []bool{anyDate},
			slotJSONCanonDigests:   []map[[32]byte]struct{}{digests},
			allSameTargets:         true,
			commonTargets:          []string{"jobs"},
			sameAnswerAllOK:        false,
		}
	}
	liveT := outsideTarget{kind: "sql", targets: []string{"jobs"}}
	baseOpts := dynamicval.Options{}

	t.Run("numeric_1_vs_1_0_undated", func(t *testing.T) {
		rec17 := `{"customer":"c-17","qty":1}`
		rec18 := `{"customer":"c-18","qty":1}`
		live10 := `{"customer":"c-17","qty":1.0}`
		liveDiff := `{"customer":"c-17","qty":2}`

		dRec, digRec, okRec := inspectJSONContainer(rec17)
		dLive, digLive, okLive := inspectJSONContainer(live10)
		if dRec || dLive || !okRec || !okLive || digRec != digLive {
			t.Fatalf("expected 1 and 1.0 to share canonical digest without date flag: rec=(%v,%v) live=(%v,%v) eq=%v",
				dRec, okRec, dLive, okLive, digRec == digLive)
		}

		b := mkBucket(rec17, rec18)
		refused, jsonRefused := sharedOutsideReadBucketCanFastRefuseKind(
			b, []byte("live-1.0"), liveT,
			[]outsideReadFilterSlot{{key: "tds_p1", field: "@p1", val: live10}},
			baseOpts,
		)
		if refused || jsonRefused {
			t.Fatalf("numeric 1 vs 1.0 must pass through to full matcher, got refused=%v jsonRefused=%v", refused, jsonRefused)
		}

		refusedDiff, jsonRefusedDiff := sharedOutsideReadBucketCanFastRefuseKind(
			b, []byte("live-qty-2"), liveT,
			[]outsideReadFilterSlot{{key: "tds_p1", field: "@p1", val: liveDiff}},
			baseOpts,
		)
		if !refusedDiff || !jsonRefusedDiff {
			t.Fatalf("unknown undated qty=2 must still fast-refuse, got refused=%v jsonRefused=%v", refusedDiff, jsonRefusedDiff)
		}
	})

	t.Run("nested_json_string_jackson_date", func(t *testing.T) {
		rec17 := `{"customer":"c-17","meta":"{\"since\":[2026,12,27,10,0,21]}"}`
		rec18 := `{"customer":"c-18","meta":"{\"since\":[2026,12,27,10,0,21]}"}`
		live17 := `{"customer":"c-17","meta":"{\"since\":[2026,12,28,10,0,21]}"}`

		if hasDate, _, _ := inspectJSONContainer(rec17); !hasDate {
			t.Fatalf("expected nested JSON-in-string Jackson date in recorded payload to set hasDate=true")
		}
		if hasDate, _, _ := inspectJSONContainer(live17); !hasDate {
			t.Fatalf("expected nested JSON-in-string Jackson date in live payload to set hasDate=true")
		}

		b := mkBucket(rec17, rec18)
		_, jsonRefused := sharedOutsideReadBucketCanFastRefuseKind(
			b, []byte("live-nested-jackson"), liveT,
			[]outsideReadFilterSlot{{key: "tds_p1", field: "@p1", val: live17}},
			baseOpts,
		)
		if jsonRefused {
			t.Fatalf("nested JSON-in-string Jackson date must NOT skip full matcher (jsonContainerRefused=true)")
		}

		// Control: undated nested JSON string with differing static tag still fast-refuses.
		bUndated := mkBucket(
			`{"customer":"c-17","meta":"{\"tag\":\"alpha\"}"}`,
			`{"customer":"c-18","meta":"{\"tag\":\"alpha\"}"}`,
		)
		refU, jsonRefU := sharedOutsideReadBucketCanFastRefuseKind(
			bUndated, []byte("live-nested-undated"), liveT,
			[]outsideReadFilterSlot{{key: "tds_p1", field: "@p1", val: `{"customer":"c-17","meta":"{\"tag\":\"beta\"}"}`}},
			baseOpts,
		)
		if !refU || !jsonRefU {
			t.Fatalf("undated nested JSON string diff must still fast-refuse, got refused=%v jsonRefused=%v", refU, jsonRefU)
		}
	})

	t.Run("depth_and_node_limit_fails_safe", func(t *testing.T) {
		deep := strings.Repeat("[", 36) + `"x"` + strings.Repeat("]", 36)
		if hasDate, _, valid := inspectJSONContainer(deep); !hasDate || valid {
			t.Fatalf("deep JSON (>32 levels) must fail safe to hasDate=true, valid=false, got (%v,%v)", hasDate, valid)
		}
		var wide strings.Builder
		wide.WriteByte('[')
		for i := 0; i < 2100; i++ {
			if i > 0 {
				wide.WriteByte(',')
			}
			wide.WriteString(`"v"`)
		}
		wide.WriteByte(']')
		if hasDate, _, valid := inspectJSONContainer(wide.String()); !hasDate || valid {
			t.Fatalf("wide JSON (>2048 nodes) must fail safe to hasDate=true, valid=false, got (%v,%v)", hasDate, valid)
		}
	})
}
