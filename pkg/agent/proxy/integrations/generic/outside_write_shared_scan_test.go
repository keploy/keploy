package generic

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"math/rand"
	"slices"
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
	now          time.Time
	recordedSet  []*models.Mock
	recByKey     map[string][]*models.Mock
	knownRecVals map[string]bool
}

func (db *sharedWriteScanKeptMockDB) setRecordedSet(all []*models.Mock) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.recordedSet = all
	db.recByKey = make(map[string][]*models.Mock, len(all)*2)
	db.knownRecVals = make(map[string]bool, len(all))
	for _, m := range all {
		if m == nil {
			continue
		}
		for _, k := range genericRecordedRequestKeys(m) {
			db.recByKey[k] = append(db.recByKey[k], m)
		}
		if raw, ok := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024); ok {
			for _, u := range ruleAUUIDRe.FindAllString(string(raw), 8) {
				db.knownRecVals[strings.ToLower(u)] = true
			}
			if info := buildPreparedTDSInfo(raw); info != nil && info.rpcOK {
				for _, p := range info.rpc.params {
					if dynamicval.IsUUID(p.val) {
						db.knownRecVals[strings.ToLower(p.val)] = true
					}
				}
			}
		}
	}
}

func (db *sharedWriteScanKeptMockDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.GENERIC {
		return true, nil
	}
	db.mu.RLock()
	list := db.recordedSet
	db.mu.RUnlock()
	if len(list) == 0 {
		return false, nil
	}
	for _, m := range list {
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			break
		}
	}
	return true, nil
}

func (db *sharedWriteScanKeptMockDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return db.RangeRecordedSet(models.GENERIC, visit)
}

func (db *sharedWriteScanKeptMockDB) RangeRecordedSetByKeys(_ integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.GENERIC {
		return true, nil
	}
	db.mu.RLock()
	idx := db.recByKey
	db.mu.RUnlock()
	if len(idx) == 0 {
		return false, nil
	}
	seen := make(map[string]struct{}, 8)
	for _, k := range keys {
		for _, m := range idx[k] {
			if m == nil {
				continue
			}
			if _, dup := seen[m.Name]; dup {
				continue
			}
			seen[m.Name] = struct{}{}
			mk := m
			if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
				return true, nil
			}
		}
	}
	return true, nil
}

func (db *sharedWriteScanKeptMockDB) AppClockNow(fallback time.Time) (time.Time, bool) {
	if !db.now.IsZero() {
		return db.now, true
	}
	return fallback, false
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

func (db *sharedWriteScanKeptMockDB) DynamicValKnownValue(string) bool { return false }
func (db *sharedWriteScanKeptMockDB) DynamicValRecordedValue(v string) bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.knownRecVals[strings.ToLower(strings.TrimSpace(v))]
}

func (db *sharedWriteScanKeptMockDB) OwnedByTest(m *models.Mock) (bool, bool) {
	if m == nil || db.sched == nil {
		return false, false
	}
	if db.bgNames[m.Name] {
		return false, true
	}
	if db.sched.Contains(m.Spec.ReqTimestampMock) {
		return true, true
	}
	return false, true
}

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
func (db *sharedWriteScanKeptMockDB) ExactServing() bool            { return db.exactServing }
func (db *sharedWriteScanKeptMockDB) OutsideTestView() (bool, bool) { return db.outsideView, true }
func (db *sharedWriteScanKeptMockDB) OutsideTestPool(models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	if !db.outsideView {
		return nil, nil, false
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	out := make([]*models.Mock, 0, len(db.filtered)+len(db.unfiltered))
	out = append(out, db.filtered...)
	out = append(out, db.unfiltered...)
	return out, nil, true
}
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

func buildTDSSpExecuteSQLListWriteRPC(sqlText, paramDecl string, params []string) []byte {
	encUTF16 := func(s string) []byte {
		out := make([]byte, len(s)*2)
		for i := 0; i < len(s); i++ {
			out[2*i] = s[i]
		}
		return out
	}
	appendNVarchar := func(dst []byte, val string) []byte {
		u16 := encUTF16(val)
		dst = append(dst, 0x00, 0x00) // empty name, status flags
		dst = append(dst, 0xe7)       // NVARCHARTYPE
		maxLen := len(u16)
		if maxLen < 2 {
			maxLen = 2
		}
		if maxLen > 8000 {
			maxLen = 8000
		}
		dst = append(dst, byte(maxLen), byte(maxLen>>8))
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34) // collation
		dst = append(dst, byte(len(u16)), byte(len(u16)>>8))
		dst = append(dst, u16...)
		return dst
	}
	// ALL_HEADERS (totalLen=22, headerLen=18, type=0x0002, txDesc=0, outstanding=1)
	var body []byte
	body = append(body,
		0x16, 0x00, 0x00, 0x00,
		0x12, 0x00, 0x00, 0x00,
		0x02, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x01, 0x00, 0x00, 0x00,
	)
	// ProcIDSwitch 0xFFFF + sp_executesql (procID=10) + optionFlags=0
	body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
	body = appendNVarchar(body, sqlText)
	body = appendNVarchar(body, paramDecl)
	for _, p := range params {
		body = appendNVarchar(body, p)
	}
	pktLen := 8 + len(body)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x03 // RPC
	pkt[1] = 0x01 // EOM
	pkt[2] = byte(pktLen >> 8)
	pkt[3] = byte(pktLen)
	pkt[6] = 0x01
	copy(pkt[8:], body)
	return pkt
}

func TestSQLServer_ListWriteBetweenTests_200Callers_SingleSharedPass(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sqlStmt := "INSERT INTO log_tbl(id, payload) VALUES (@p1, @p2)"
	paramDecl := "@p1 nvarchar(64),@p2 nvarchar(4000)"
	bareReceiptResp := []byte{0x04, 0x01, 0x00, 0x15, 0x00, 0x33, 0x01, 0x00, 0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	pad := strings.Repeat("x", 500)

	mkUUID := func(prefix string, seq int) string {
		// Real-entropy 36-char v4 UUIDs (48-bit node masked to 12 hex chars).
		node := (uint64(seq)*0x9e3779b1 + 0x123456789abc) & 0xffffffffffff
		return fmt.Sprintf("%s-%04x-4%03x-9%03x-%012x",
			prefix, (seq*37+0x1a2b)&0xffff, (seq*13+0x3c4)&0xfff, (seq*29+0x5e6)&0xfff, node)
	}
	mkListWrite := func(i int, day string, flipped bool, changedStatic bool) []byte {
		id := mkUUID("e3a19c20", i)
		nameA, nameB := "laptop", "mouse"
		if changedStatic {
			nameA, nameB = "changed-desk-a", "changed-chair-b"
		}
		itemA := fmt.Sprintf(`{"id":%q,"name":%q,"pad":%q}`, mkUUID("c94f82e1", i*2+1), nameA, pad)
		itemB := fmt.Sprintf(`{"id":%q,"name":%q,"pad":%q}`, mkUUID("7d2e61b4", i*2+2), nameB, pad)
		var payload string
		if flipped {
			payload = fmt.Sprintf(`{"day":%q,"items":[%s,%s]}`, day, itemB, itemA)
		} else {
			payload = fmt.Sprintf(`{"day":%q,"items":[%s,%s]}`, day, itemA, itemB)
		}
		return buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{id, payload})
	}

	buildPool := func(numWrites int) ([]*models.Mock, map[string]bool) {
		mocks := make([]*models.Mock, 0, numWrites+300)
		bgNames := make(map[string]bool, numWrites+300)
		for i := 0; i < numWrites; i++ {
			raw := mkListWrite(i+1, "2026-12-27", false, false)
			nm := fmt.Sprintf("mssql-listw-%04d", i)
			mocks = append(mocks, makeBinaryGenericMock(nm, raw, bareReceiptResp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
			bgNames[nm] = true
		}
		readSQL := "SELECT value FROM own WHERE id = @p1"
		for i := 0; i < 300; i++ {
			raw := buildTDSSpExecuteSQLListWriteRPC(readSQL, "@p1 nvarchar(64)", []string{mkUUID("4b8d1f72", i+1)})
			nm := fmt.Sprintf("mssql-read-%04d", i)
			mocks = append(mocks, makeBinaryGenericMock(nm, raw, bareReceiptResp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
			bgNames[nm] = true
		}
		return mocks, bgNames
	}

	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	baseOpts := dynamicval.Options{
		RecordedAt: recTS.Add(21 * time.Second),
		Now:        liveNow,
		AppZone:    time.UTC,
	}

	runBurst := func(t *testing.T, mocks []*models.Mock, bgNames map[string]bool, outsideView bool, callers int, flipped bool, changedStatic bool, extraTag string) (int, int, int64) {
		t.Helper()
		db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, outsideView)
		resetGenericSharedOutsideWriteScanStats()
		var wg sync.WaitGroup
		gate := make(chan struct{})
		var answered atomic.Int32
		claimedNames := make(chan string, callers)
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				liveRaw := mkListWrite(900000+id, "2026-12-28", flipped, changedStatic)
				reqBuff := [][]byte{liveRaw}
				writeCtx, sbeClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
					db.mu.Lock()
					defer db.mu.Unlock()
					if db.usedNames[cand.Name] {
						return false
					}
					db.usedNames[cand.Name] = true
					return true
				})
				<-gate
				matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
					writeCtx, zap.NewNop(), db, reqBuff, mocks, false, "direct", extraTag, nil, nil, baseOpts,
				)
				if refusePause || matched == nil {
					return
				}
				if sbeClaim != nil && sbeClaim.claimed == matched {
					answered.Add(1)
					claimedNames <- matched.Name
					return
				}
				db.mu.Lock()
				if !db.usedNames[matched.Name] {
					db.usedNames[matched.Name] = true
					db.mu.Unlock()
					answered.Add(1)
					claimedNames <- matched.Name
					return
				}
				db.mu.Unlock()
			}(c)
		}
		close(gate)
		wg.Wait()
		close(claimedNames)
		distinct := make(map[string]struct{}, callers)
		for nm := range claimedNames {
			distinct[nm] = struct{}{}
		}
		return int(answered.Load()), len(distinct), genericOutsideWriteFallbackPasses.Load()
	}

	t.Run("index_o1_200c_between_tests", func(t *testing.T) {
		mocks, bgNames := buildPool(1200)
		ans, dist, passes := runBurst(t, mocks, bgNames, true, 200, true, false, "listw-idx")
		t.Logf("index O(1) 200c between tests: answered=%d/200 distinct=%d fallback_passes=%d", ans, dist, passes)
		if passes != 0 {
			t.Fatalf("expected 0 fallback passes via ShapeBucketIndex, got %d", passes)
		}
		if ans != 200 || dist != 200 {
			t.Fatalf("expected 200/200 distinct receipts, got answered=%d distinct=%d", ans, dist)
		}
	})

	t.Run("batched_fallback_single_pass_200c", func(t *testing.T) {
		mocks, bgNames := buildPool(1200)
		prevBypass := shapeBucketBypassForTest.Swap(true)
		defer shapeBucketBypassForTest.Store(prevBypass)
		ans, dist, passes := runBurst(t, mocks, bgNames, true, 200, true, false, "listw-fb")
		t.Logf("batched fallback 200c between tests: answered=%d/200 distinct=%d passes=%d", ans, dist, passes)
		if passes > 6 {
			t.Fatalf("expected <= 6 shared fallback passes for 200 callers, got %d", passes)
		}
		if ans != 200 || dist != 200 {
			t.Fatalf("expected 200/200 distinct receipts, got answered=%d distinct=%d", ans, dist)
		}
	})

	t.Run("class_n_kept_and_flipped_300_between_and_open", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			outsideView bool
			flipped     bool
			callers     int
		}{
			{"row_i_kept_between_1c", true, false, 1},
			{"row_i_kept_between_200c", true, false, 200},
			{"row_i_kept_open_200c", false, false, 200},
			{"row_ii_flipped_between_1c", true, true, 1},
			{"row_ii_flipped_between_200c", true, true, 200},
			{"row_ii_flipped_open_200c", false, true, 200},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mocks, bgNames := buildPool(300)
				ans, dist, passes := runBurst(t, mocks, bgNames, tc.outsideView, tc.callers, tc.flipped, false, "cn-"+tc.name)
				if passes != 0 {
					t.Fatalf("%s: expected 0 fallback passes, got %d", tc.name, passes)
				}
				if ans != tc.callers || dist != tc.callers {
					t.Fatalf("%s: expected %d/%d distinct receipts, got answered=%d distinct=%d", tc.name, tc.callers, tc.callers, ans, dist)
				}
			})
		}
	})

	t.Run("class_n_part2_1x300_by_visit_count", func(t *testing.T) {
		resetGenericCandidateVisitsForTest(true)
		defer resetGenericCandidateVisitsForTest(false)

		mkRowIII := func(i int, day string, epoch int64, flipped bool) []byte {
			id := mkUUID("e3a19c20", i)
			oid1 := fmt.Sprintf("%08x9f3a%04x2b1c%04x", uint32(epoch), (i*31+0x5678)&0xffff, (i*43+0x9abc)&0xffff)
			oid2 := fmt.Sprintf("%08x4c2d%04x8e7f%04x", uint32(epoch), (i*37+0x6789)&0xffff, (i*53+0xabcd)&0xffff)
			itemA := fmt.Sprintf(`{"ts":%d,"oid":%q,"name":"laptop"}`, epoch, oid1)
			itemB := fmt.Sprintf(`{"ts":%d,"oid":%q,"name":"mouse"}`, epoch, oid2)
			payload := fmt.Sprintf(`{"day":%q,"items":[%s,%s]}`, day, itemA, itemB)
			if flipped {
				payload = fmt.Sprintf(`{"day":%q,"items":[%s,%s]}`, day, itemB, itemA)
			}
			return buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{id, payload})
		}

		// Verify embedded /orders/<uuid>, urn:uuid:<uuid>, mongo/<ObjectID>,
		// doc:<ULID>, and bare ULID inside a TDS write JSON list stay
		// ShapeBucketSlotUnsafe (never sorted/indexed as fixed text; B3).
		uPath := mkUUID("c94f82e1", 77)
		pathPkt := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{
			mkUUID("e3a19c20", 77),
			fmt.Sprintf(`{"items":[{"path":"/orders/%s","urn":"urn:uuid:%s","name":"laptop"}]}`, uPath, uPath),
		})
		if lv, ok := ExtractGenericShapeBucketLive([][]byte{pathPkt}, pathPkt, prepareGenericPayload(pathPkt, false), 0); !ok || len(lv.Slots) != 2 || lv.Slots[1].Class != integrations.ShapeBucketSlotUnsafe {
			t.Fatalf("TDS JSON list with /orders/<uuid> and urn:uuid:<uuid> must stay ShapeBucketSlotUnsafe, got ok=%v slots=%+v", ok, lv.Slots)
		}
		for _, wrapped := range []struct {
			label string
			val   string
		}{
			{"mongo_oid", "mongo/507f1f77bcf86cd799439011"},
			{"doc_ulid", "doc:01ARZ3NDEKTSV4RRFFQ69G5FAV"},
			{"bare_ulid", "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
		} {
			wPkt := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{
				mkUUID("e3a19c20", 78),
				fmt.Sprintf(`{"event":"created","links":[%q]}`, wrapped.val),
			})
			if lv, ok := ExtractGenericShapeBucketLive([][]byte{wPkt}, wPkt, prepareGenericPayload(wPkt, false), 0); !ok || len(lv.Slots) != 2 || lv.Slots[1].Class != integrations.ShapeBucketSlotUnsafe {
				t.Fatalf("B3 %s (%q) inside TDS JSON list must stay ShapeBucketSlotUnsafe, got ok=%v slots=%+v", wrapped.label, wrapped.val, ok, lv.Slots)
			}
		}

		for _, tc := range []struct {
			name    string
			rowIII  bool
			flipped bool
		}{
			{"row_i_kept_1x300", false, false},
			{"row_ii_flipped_1x300", false, true},
			{"row_iii_epoch_oid_1x300", true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const n = 300
				mocks := make([]*models.Mock, 0, n)
				bgNames := make(map[string]bool, n)
				for i := 0; i < n; i++ {
					var raw []byte
					if tc.rowIII {
						raw = mkRowIII(i+1, "2026-12-27", recTS.Add(21*time.Second).Unix(), false)
					} else {
						raw = mkListWrite(i+1, "2026-12-27", false, false)
					}
					nm := fmt.Sprintf("cn2-%s-%04d", tc.name, i)
					mocks = append(mocks, makeBinaryGenericMock(nm, raw, bareReceiptResp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
					bgNames[nm] = true
				}
				db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
				resetGenericSharedOutsideWriteScanStats()
				resetGenericCandidateVisitsForTest(true)
				distinct := make(map[string]struct{}, n)
				for i := 0; i < n; i++ {
					var liveRaw []byte
					if tc.rowIII {
						liveRaw = mkRowIII(900000+i, "2026-12-28", liveNow.Unix(), tc.flipped)
					} else {
						liveRaw = mkListWrite(900000+i, "2026-12-28", tc.flipped, false)
					}
					writeCtx, sbeClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
						db.mu.Lock()
						defer db.mu.Unlock()
						if db.usedNames[cand.Name] {
							return false
						}
						db.usedNames[cand.Name] = true
						return true
					})
					matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
						writeCtx, zap.NewNop(), db, [][]byte{liveRaw}, mocks, false, "direct", "cn2-"+tc.name, nil, nil, baseOpts,
					)
					if refusePause || matched == nil || sbeClaim == nil || sbeClaim.claimed != matched {
						t.Fatalf("%s call %d failed: matched=%v refuse=%v", tc.name, i, matched != nil, refusePause)
					}
					distinct[matched.Name] = struct{}{}
				}
				visits := genericCandidateVisitsForTest.Load()
				passes := genericOutsideWriteFallbackPasses.Load()
				t.Logf("%s: distinct=%d/%d visits=%d (%.2f/call) passes=%d",
					tc.name, len(distinct), n, visits, float64(visits)/float64(n), passes)
				if len(distinct) != n {
					t.Fatalf("%s: expected %d distinct receipts, got %d", tc.name, n, len(distinct))
				}
				if passes != 0 {
					t.Fatalf("%s: expected 0 fallback passes, got %d", tc.name, passes)
				}
				if visits > int64(n*2) {
					t.Fatalf("%s: expected <= %d candidate visits (<=2/call), got %d", tc.name, n*2, visits)
				}
			})
		}
	})

	t.Run("generic_json_write_list_only_slot_unsafe_1x300", func(t *testing.T) {
		resetGenericCandidateVisitsForTest(true)
		defer resetGenericCandidateVisitsForTest(false)
		const n = 300
		mkGen := func(i int, customer, day string, flipped bool) string {
			u1 := mkUUID("c94f82e1", i*2+1)
			u2 := mkUUID("7d2e61b4", i*2+2)
			a := fmt.Sprintf(`{"id":%q,"name":"laptop"}`, u1)
			b := fmt.Sprintf(`{"id":%q,"name":"mouse"}`, u2)
			if flipped {
				return fmt.Sprintf("WRITE log {\"customer\":%q,\"day\":%q,\"items\":[%s,%s]}\n", customer, day, b, a)
			}
			return fmt.Sprintf("WRITE log {\"customer\":%q,\"day\":%q,\"items\":[%s,%s]}\n", customer, day, a, b)
		}
		mocks := make([]*models.Mock, 0, n*2)
		bgNames := make(map[string]bool, n*2)
		for i := 0; i < n; i++ {
			nmA := fmt.Sprintf("gen-c17-%04d", i)
			mocks = append(mocks, makePlainLineGenericMock(nmA, mkGen(i+1, "c-17", "2026-12-27", false), "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
			bgNames[nmA] = true
			nmB := fmt.Sprintf("gen-c18-%04d", i)
			mocks = append(mocks, makePlainLineGenericMock(nmB, mkGen(i+1, "c-18", "2026-12-27", false), "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
			bgNames[nmB] = true
		}
		db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
		resetGenericSharedOutsideWriteScanStats()
		resetGenericCandidateVisitsForTest(true)
		distinct := make(map[string]struct{}, n)
		for i := 0; i < n; i++ {
			liveRaw := []byte(mkGen(900000+i, "c-17", "2026-12-28", true))
			writeCtx, sbeClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
				db.mu.Lock()
				defer db.mu.Unlock()
				if db.usedNames[cand.Name] {
					return false
				}
				db.usedNames[cand.Name] = true
				return true
			})
			matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
				writeCtx, zap.NewNop(), db, [][]byte{liveRaw}, mocks, false, "direct", "gen-listw", nil, nil, baseOpts,
			)
			if refusePause || matched == nil || sbeClaim == nil || sbeClaim.claimed != matched {
				t.Fatalf("generic list write %d failed: matched=%v refuse=%v", i, matched != nil, refusePause)
			}
			if !strings.HasPrefix(matched.Name, "gen-c17-") {
				t.Fatalf("customer c-17 must narrow via index, got %s", matched.Name)
			}
			distinct[matched.Name] = struct{}{}
		}
		visits := genericCandidateVisitsForTest.Load()
		passes := genericOutsideWriteFallbackPasses.Load()
		t.Logf("generic JSON list write 1x300: distinct=%d/%d visits=%d (%.2f/call) passes=%d",
			len(distinct), n, visits, float64(visits)/float64(n), passes)
		if len(distinct) != n || passes != 0 || visits > int64(n*2) {
			t.Fatalf("expected 300/300 distinct, passes=0, visits<=%d; got distinct=%d passes=%d visits=%d",
				n*2, len(distinct), passes, visits)
		}
	})

	t.Run("batched_fallback_b1_b2_b3_regressions", func(t *testing.T) {
		prevBypass := shapeBucketBypassForTest.Swap(true)
		defer shapeBucketBypassForTest.Store(prevBypass)
		prevDisable := genericDisableSharedWriteScanForTest.Swap(true)
		defer genericDisableSharedWriteScanForTest.Store(prevDisable)

		// B1: recording #150 (past 64 non-matching siblings) must be found and
		// served by the single shared pass, never refused at #64.
		t.Run("b1_finds_recording_at_150_past_64", func(t *testing.T) {
			resetGenericSharedOutsideWriteScanStats()
			const total = 300
			mocks := make([]*models.Mock, 0, total)
			bgNames := make(map[string]bool, total)
			for i := 0; i < total; i++ {
				changed := i != 150
				raw := mkListWrite(i+1, "2026-12-27", false, changed)
				nm := fmt.Sprintf("b1-rec-%04d", i)
				mocks = append(mocks, makeBinaryGenericMock(nm, raw, bareReceiptResp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
				bgNames[nm] = true
			}
			db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
			liveRaw := mkListWrite(900150, "2026-12-28", true, false)
			writeCtx, sbeClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
				db.mu.Lock()
				defer db.mu.Unlock()
				if db.usedNames[cand.Name] {
					return false
				}
				db.usedNames[cand.Name] = true
				return true
			})
			matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
				writeCtx, zap.NewNop(), db, [][]byte{liveRaw}, mocks, false, "direct", "b1-150", nil, nil, baseOpts,
			)
			if refusePause || matched == nil || matched.Name != "b1-rec-0150" || sbeClaim == nil || sbeClaim.claimed != matched {
				t.Fatalf("expected recording b1-rec-0150 past #64, got matched=%v refuse=%v", matched, refusePause)
			}
			if passes := genericOutsideWriteFallbackPasses.Load(); passes != 1 {
				t.Fatalf("expected 1 batched fallback pass for b1, got %d", passes)
			}
		})

		// B2: 8 concurrent waves on 8 distinct shapes must never evict each
		// other's ephemeral prep slots or abort prematurely, and leave 0
		// retained entries after waves complete.
		t.Run("b2_8_concurrent_waves_no_eviction", func(t *testing.T) {
			const waves = 8
			const perWave = 40
			mocks := make([]*models.Mock, 0, waves*perWave)
			bgNames := make(map[string]bool, waves*perWave)
			mkShape := func(w, seq int, day string) []byte {
				stmt := fmt.Sprintf("INSERT INTO log_tbl_%d(id, payload) VALUES (@p1, @p2)", w)
				id := mkUUID("e3a19c20", w*1000+seq)
				itemA := fmt.Sprintf(`{"id":%q,"name":"laptop","pad":%q}`, mkUUID("c94f82e1", w*2000+seq*2+1), pad)
				itemB := fmt.Sprintf(`{"id":%q,"name":"mouse","pad":%q}`, mkUUID("7d2e61b4", w*2000+seq*2+2), pad)
				payload := fmt.Sprintf(`{"day":%q,"items":[%s,%s]}`, day, itemA, itemB)
				return buildTDSSpExecuteSQLListWriteRPC(stmt, paramDecl, []string{id, payload})
			}
			for w := 0; w < waves; w++ {
				for i := 0; i < perWave; i++ {
					nm := fmt.Sprintf("b2-w%d-%03d", w, i)
					mocks = append(mocks, makeBinaryGenericMock(nm, mkShape(w, i+1, "2026-12-27"), bareReceiptResp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
					bgNames[nm] = true
				}
			}
			db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
			var wg sync.WaitGroup
			gate := make(chan struct{})
			var answered atomic.Int32
			const callersPerWave = 10
			for w := 0; w < waves; w++ {
				for c := 0; c < callersPerWave; c++ {
					wg.Add(1)
					go func(wi, ci int) {
						defer wg.Done()
						liveRaw := mkShape(wi, 9000+ci, "2026-12-28")
						writeCtx, sbeClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
							db.mu.Lock()
							defer db.mu.Unlock()
							if db.usedNames[cand.Name] {
								return false
							}
							db.usedNames[cand.Name] = true
							return true
						})
						<-gate
						matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
							writeCtx, zap.NewNop(), db, [][]byte{liveRaw}, mocks, false, "direct", fmt.Sprintf("b2-w%d", wi), nil, nil, baseOpts,
						)
						if !refusePause && matched != nil && sbeClaim != nil && sbeClaim.claimed == matched {
							answered.Add(1)
						}
					}(w, c)
				}
			}
			close(gate)
			wg.Wait()
			if got := answered.Load(); got != waves*callersPerWave {
				t.Fatalf("expected %d/%d distinct answers across 8 concurrent waves, got %d", waves*callersPerWave, waves*callersPerWave, got)
			}
			echo, _, _, _ := getGenericDynamicEcho(db)
			echo.ephemeralPrepMu.Lock()
			rem := len(echo.ephemeralPreps)
			echo.ephemeralPrepMu.Unlock()
			if rem != 0 {
				t.Fatalf("expected 0 retained ephemeralPreps after waves finish, got %d", rem)
			}
		})

		// B3: 50 concurrent writers sending byte-identical request payloads
		// must claim 50 distinct unused recordings, not coalesce onto 1.
		t.Run("b3_identical_writers_claim_distinct_recordings", func(t *testing.T) {
			mocks, bgNames := buildPool(400)
			db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
			identicalRaw := mkListWrite(999999, "2026-12-28", true, false)
			const callers = 50
			var wg sync.WaitGroup
			gate := make(chan struct{})
			claimed := make(chan string, callers)
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					writeCtx, sbeClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
						db.mu.Lock()
						defer db.mu.Unlock()
						if db.usedNames[cand.Name] {
							return false
						}
						db.usedNames[cand.Name] = true
						return true
					})
					<-gate
					matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
						writeCtx, zap.NewNop(), db, [][]byte{identicalRaw}, mocks, false, "direct", "b3-ident", nil, nil, baseOpts,
					)
					if !refusePause && matched != nil && sbeClaim != nil && sbeClaim.claimed == matched {
						claimed <- matched.Name
					}
				}()
			}
			close(gate)
			wg.Wait()
			close(claimed)
			distinct := make(map[string]struct{}, callers)
			for nm := range claimed {
				distinct[nm] = struct{}{}
			}
			if len(distinct) != callers {
				t.Fatalf("expected %d distinct claimed recordings for identical concurrent writers, got %d", callers, len(distinct))
			}
		})
	})

	t.Run("index_b1_finds_recording_past_64_tds_and_generic", func(t *testing.T) {
		// Index ON (no bypass): matching recordings sit at #150..#349 behind
		// 150 non-fitting siblings of the same shape (> 256 total). Both 1 and
		// 200 concurrent callers must find and serve them (never refuse at #64).
		t.Run("tds_1c_and_200c", func(t *testing.T) {
			for _, callers := range []int{1, 200} {
				t.Run(fmt.Sprintf("%dc", callers), func(t *testing.T) {
					const total = 400
					mocks := make([]*models.Mock, 0, total)
					bgNames := make(map[string]bool, total)
					for i := 0; i < total; i++ {
						changed := i < 150
						raw := mkListWrite(i+1, "2026-12-27", false, changed)
						nm := fmt.Sprintf("idx-b1-tds-%d-%04d", callers, i)
						mocks = append(mocks, makeBinaryGenericMock(nm, raw, bareReceiptResp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
						bgNames[nm] = true
					}
					ans, dist, _ := runBurst(t, mocks, bgNames, true, callers, true, false, fmt.Sprintf("idx-b1-tds-%d", callers))
					if ans != callers || dist != callers {
						t.Fatalf("TDS index-ON past #64 (%dc): expected %d/%d distinct, got ans=%d dist=%d", callers, callers, callers, ans, dist)
					}
				})
			}
		})

		t.Run("generic_json_1c_and_200c", func(t *testing.T) {
			mkGenList := func(i int, day string, flipped, changed bool) string {
				u1 := mkUUID("c94f82e1", i*2+1)
				u2 := mkUUID("7d2e61b4", i*2+2)
				nA, nB := "laptop", "mouse"
				if changed {
					nA, nB = "changed-desk-a", "changed-chair-b"
				}
				a := fmt.Sprintf(`{"id":%q,"name":%q}`, u1, nA)
				b := fmt.Sprintf(`{"id":%q,"name":%q}`, u2, nB)
				if flipped {
					return fmt.Sprintf("WRITE log {\"id\":%q,\"day\":%q,\"items\":[%s,%s]}\n", mkUUID("e3a19c20", i), day, b, a)
				}
				return fmt.Sprintf("WRITE log {\"id\":%q,\"day\":%q,\"items\":[%s,%s]}\n", mkUUID("e3a19c20", i), day, a, b)
			}
			for _, callers := range []int{1, 200} {
				t.Run(fmt.Sprintf("%dc", callers), func(t *testing.T) {
					const total = 400
					mocks := make([]*models.Mock, 0, total)
					bgNames := make(map[string]bool, total)
					for i := 0; i < total; i++ {
						changed := i < 150
						nm := fmt.Sprintf("idx-b1-gen-%d-%04d", callers, i)
						mocks = append(mocks, makePlainLineGenericMock(nm, mkGenList(i+1, "2026-12-27", false, changed), "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
						bgNames[nm] = true
					}
					db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
					var wg sync.WaitGroup
					gate := make(chan struct{})
					claimed := make(chan string, callers)
					for c := 0; c < callers; c++ {
						wg.Add(1)
						go func(id int) {
							defer wg.Done()
							liveRaw := []byte(mkGenList(900000+id, "2026-12-28", true, false))
							writeCtx, sbeClaim := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
								db.mu.Lock()
								defer db.mu.Unlock()
								if db.usedNames[cand.Name] {
									return false
								}
								db.usedNames[cand.Name] = true
								return true
							})
							<-gate
							matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
								writeCtx, zap.NewNop(), db, [][]byte{liveRaw}, mocks, false, "direct", fmt.Sprintf("idx-b1-gen-%d", callers), nil, nil, baseOpts,
							)
							if !refusePause && matched != nil && sbeClaim != nil && sbeClaim.claimed == matched {
								claimed <- matched.Name
							}
						}(c)
					}
					close(gate)
					wg.Wait()
					close(claimed)
					distinct := make(map[string]struct{}, callers)
					for nm := range claimed {
						distinct[nm] = struct{}{}
					}
					if len(distinct) != callers {
						t.Fatalf("Generic JSON index-ON past #64 (%dc): expected %d distinct, got %d", callers, callers, len(distinct))
					}
				})
			}
		})
	})

	t.Run("index_honors_noise_marks_on_json_write", func(t *testing.T) {
		for _, poolSize := range []int{20, 300} {
			t.Run(fmt.Sprintf("pool_%d", poolSize), func(t *testing.T) {
				mocks := make([]*models.Mock, 0, poolSize)
				bgNames := make(map[string]bool, poolSize)
				for i := 0; i < poolSize; i++ {
					id := mkUUID("e3a19c20", i+1)
					recSecret := fmt.Sprintf("sec-rec-%04d", i)
					req := fmt.Sprintf("WRITE log {\"id\":%q,\"secret\":%q,\"items\":[{\"id\":%q,\"name\":\"laptop\"}]}\n", id, recSecret, mkUUID("c94f82e1", i+1))
					nm := fmt.Sprintf("noise-gen-%d-%04d", poolSize, i)
					m := makePlainLineGenericMock(nm, req, "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false)
					if i == poolSize-1 {
						m.Noise = []string{"^" + recSecret + "$"}
					}
					mocks = append(mocks, m)
					bgNames[nm] = true
				}
				db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
				liveReq := []byte(fmt.Sprintf("WRITE log {\"id\":%q,\"secret\":\"sec-live-xyz\",\"items\":[{\"id\":%q,\"name\":\"laptop\"}]}\n", mkUUID("e3a19c20", 9999), mkUUID("c94f82e1", 9999)))
				writeCtx, _ := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
					db.mu.Lock()
					defer db.mu.Unlock()
					if db.usedNames[cand.Name] {
						return false
					}
					db.usedNames[cand.Name] = true
					return true
				})
				matched, _, refusePause, _, _, _, _ := matchOutsideChangedWritePool(
					writeCtx, zap.NewNop(), db, [][]byte{liveReq}, mocks, false, "direct", fmt.Sprintf("noise-%d", poolSize), nil, nil, baseOpts,
				)
				wantName := fmt.Sprintf("noise-gen-%d-%04d", poolSize, poolSize-1)
				if refusePause || matched == nil || matched.Name != wantName {
					t.Fatalf("pool %d: expected noise-marked recording %s, got matched=%v refuse=%v", poolSize, wantName, matched, refusePause)
				}
			})
		}
	})

	t.Run("refused_changed_static_200c_fast", func(t *testing.T) {
		mocks, bgNames := buildPool(400)
		ans, _, passes := runBurst(t, mocks, bgNames, true, 200, false, true, "listw-ref")
		if ans != 0 {
			t.Fatalf("expected 0/200 answered for changed static list items, got %d", ans)
		}
		if passes > 6 {
			t.Fatalf("expected <= 6 shared fallback passes on refused list write, got %d", passes)
		}
	})
}

func TestOutsideWrite_Q17_FastPathEqualsFallbackEqualsFullPath(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sqlStmt := "INSERT INTO log_tbl(id, payload) VALUES (@p1, @p2)"
	paramDecl := "@p1 nvarchar(64),@p2 nvarchar(4000)"
	bareReceiptResp := []byte{0x04, 0x01, 0x00, 0x15, 0x00, 0x33, 0x01, 0x00, 0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	baseOpts := dynamicval.Options{
		RecordedAt: recTS.Add(21 * time.Second),
		Now:        liveNow,
		AppZone:    time.UTC,
	}
	mkUUID := func(prefix string, seq int) string {
		node := (uint64(seq)*0x9e3779b1 + 0x123456789abc) & 0xffffffffffff
		return fmt.Sprintf("%s-%04x-4%03x-9%03x-%012x",
			prefix, (seq*37+0x1a2b)&0xffff, (seq*13+0x3c4)&0xfff, (seq*29+0x5e6)&0xfff, node)
	}
	mkTDS := func(seq int, day, tagA, tagB string, flipped, extraItem bool) []byte {
		id := mkUUID("e3a19c20", seq)
		a := fmt.Sprintf(`{"id":%q,"name":%q}`, mkUUID("c94f82e1", seq*3+1), tagA)
		b := fmt.Sprintf(`{"id":%q,"name":%q}`, mkUUID("7d2e61b4", seq*3+2), tagB)
		items := a + "," + b
		if flipped {
			items = b + "," + a
		}
		if extraItem {
			c := fmt.Sprintf(`{"id":%q,"name":"extra"}`, mkUUID("5a1e90c3", seq*3+3))
			items = items + "," + c
		}
		return buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{id, fmt.Sprintf(`{"day":%q,"items":[%s]}`, day, items)})
	}
	mkGen := func(seq int, cust, day, tagA, tagB string, flipped, extraItem bool) []byte {
		a := fmt.Sprintf(`{"id":%q,"name":%q}`, mkUUID("c94f82e1", seq*3+1), tagA)
		b := fmt.Sprintf(`{"id":%q,"name":%q}`, mkUUID("7d2e61b4", seq*3+2), tagB)
		items := a + "," + b
		if flipped {
			items = b + "," + a
		}
		if extraItem {
			c := fmt.Sprintf(`{"id":%q,"name":"extra"}`, mkUUID("5a1e90c3", seq*3+3))
			items = items + "," + c
		}
		return []byte(fmt.Sprintf("WRITE log {\"customer\":%q,\"id\":%q,\"day\":%q,\"items\":[%s]}\n", cust, mkUUID("e3a19c20", seq), day, items))
	}

	type q17Case struct {
		name string
		raw  []byte
	}
	runParity := func(t *testing.T, label string, pool []*models.Mock, bgNames map[string]bool, outside bool, cases []q17Case) {
		t.Helper()
		type outcome struct {
			served  bool
			refused bool
			name    string
		}
		evalMode := func(mode string) ([]outcome, map[string]bool) {
			prevSB := shapeBucketBypassForTest.Load()
			prevDis := genericDisableSharedWriteScanForTest.Load()
			prevFull := outsideRuleABypassFastPathForTest.Load()
			defer func() {
				shapeBucketBypassForTest.Store(prevSB)
				genericDisableSharedWriteScanForTest.Store(prevDis)
				outsideRuleABypassFastPathForTest.Store(prevFull)
			}()
			switch mode {
			case "index":
				shapeBucketBypassForTest.Store(false)
				genericDisableSharedWriteScanForTest.Store(false)
				outsideRuleABypassFastPathForTest.Store(false)
			case "fallback":
				shapeBucketBypassForTest.Store(true)
				genericDisableSharedWriteScanForTest.Store(true)
				outsideRuleABypassFastPathForTest.Store(false)
			case "full":
				shapeBucketBypassForTest.Store(true)
				genericDisableSharedWriteScanForTest.Store(true)
				outsideRuleABypassFastPathForTest.Store(true)
			}
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
			res := make([]outcome, len(cases))
			for i, tc := range cases {
				writeCtx, _ := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
					db.mu.Lock()
					defer db.mu.Unlock()
					if db.usedNames[cand.Name] {
						return false
					}
					db.usedNames[cand.Name] = true
					return true
				})
				m, _, ref, _, _, _, _ := matchOutsideChangedWritePool(
					writeCtx, zap.NewNop(), db, [][]byte{tc.raw}, pool, !outside, "direct", label+"-"+mode, nil, nil, baseOpts,
				)
				if !ref && m != nil {
					db.mu.Lock()
					db.usedNames[m.Name] = true
					db.mu.Unlock()
					res[i] = outcome{served: true, name: m.Name}
				} else {
					res[i] = outcome{refused: true}
				}
			}
			db.mu.RLock()
			usedCopy := maps.Clone(db.usedNames)
			db.mu.RUnlock()
			return res, usedCopy
		}
		idxOut, idxUsed := evalMode("index")
		fbOut, fbUsed := evalMode("fallback")
		fullOut, fullUsed := evalMode("full")
		for i, tc := range cases {
			if idxOut[i] != fullOut[i] || fbOut[i] != fullOut[i] {
				t.Fatalf("%s case %d (%s): parity mismatch: index=%+v fallback=%+v full=%+v",
					label, i, tc.name, idxOut[i], fbOut[i], fullOut[i])
			}
		}
		if !maps.Equal(idxUsed, fullUsed) || !maps.Equal(fbUsed, fullUsed) {
			t.Fatalf("%s used-set mismatch: index=%v fallback=%v full=%v", label, idxUsed, fbUsed, fullUsed)
		}
	}

	// Build a 300-mock TDS pool where #0..#149 are group-A, #150..#299 are group-B
	// (testing past-#64 matching, reordered lists, A/A/B, length mismatch,
	// off-clock 2019 date, and changed static items).
	tdsPool := make([]*models.Mock, 0, 300)
	tdsBG := make(map[string]bool, 300)
	for i := 0; i < 300; i++ {
		tA, tB := "alpha", "beta"
		if i >= 150 {
			tA, tB = "laptop", "mouse"
		}
		nm := fmt.Sprintf("q17-tds-%04d", i)
		tdsPool = append(tdsPool, makeBinaryGenericMock(nm, mkTDS(i+1, "2026-12-27", tA, tB, false, false), bareReceiptResp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
		tdsBG[nm] = true
	}
	tdsCases := []q17Case{
		{"tds_front_kept", mkTDS(9001, "2026-12-28", "alpha", "beta", false, false)},
		{"tds_front_flipped", mkTDS(9002, "2026-12-28", "alpha", "beta", true, false)},
		{"tds_past64_at150_flipped", mkTDS(9003, "2026-12-28", "laptop", "mouse", true, false)},
		{"tds_past64_repeat_A_A_B", mkTDS(9004, "2026-12-28", "laptop", "mouse", false, false)},
		{"tds_changed_static_refuse", mkTDS(9005, "2026-12-28", "unknownA", "unknownB", false, false)},
		{"tds_extra_item_len_refuse", mkTDS(9006, "2026-12-28", "alpha", "beta", false, true)},
		{"tds_offclock_2019_refuse", mkTDS(9007, "2019-01-02", "alpha", "beta", false, false)},
	}
	runParity(t, "tds-300", tdsPool, tdsBG, true, tdsCases)

	// Build a 300-mock Generic JSON pool covering sibling customer narrowing,
	// past-#64 bucket match, flipped lists, extra item length, and 2019 date.
	genPool := make([]*models.Mock, 0, 300)
	genBG := make(map[string]bool, 300)
	for i := 0; i < 300; i++ {
		cust, tA, tB := "c-17", "alpha", "beta"
		if i >= 150 {
			tA, tB = "laptop", "mouse"
		}
		if i >= 260 {
			cust = "c-18"
		}
		nm := fmt.Sprintf("q17-gen-%04d", i)
		genPool = append(genPool, makePlainLineGenericMock(nm, string(mkGen(i+1, cust, "2026-12-27", tA, tB, false, false)), "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
		genBG[nm] = true
	}
	genCases := []q17Case{
		{"gen_c17_front_flipped", mkGen(9101, "c-17", "2026-12-28", "alpha", "beta", true, false)},
		{"gen_c17_past64_at150_flipped", mkGen(9102, "c-17", "2026-12-28", "laptop", "mouse", true, false)},
		{"gen_c18_narrowed_flipped", mkGen(9103, "c-18", "2026-12-28", "laptop", "mouse", true, false)},
		{"gen_unknown_cust_refuse", mkGen(9104, "c-99", "2026-12-28", "alpha", "beta", false, false)},
		{"gen_changed_static_refuse", mkGen(9105, "c-17", "2026-12-28", "unknownA", "unknownB", false, false)},
		{"gen_extra_item_len_refuse", mkGen(9106, "c-17", "2026-12-28", "alpha", "beta", false, true)},
		{"gen_offclock_2019_refuse", mkGen(9107, "c-17", "2019-01-02", "alpha", "beta", false, false)},
	}
	runParity(t, "gen-300", genPool, genBG, true, genCases)

	// B4: seeded random calls comparing exact recording name,
	// refusal, and used set with noise-marked rows in the pool (gap and open).
	rng := rand.New(rand.NewSource(20261229))
	randPool := make([]*models.Mock, 0, 290)
	randBG := make(map[string]bool, 290)
	for i := 0; i < 280; i++ {
		cust, tA, tB := "c-17", "alpha", "beta"
		if i >= 140 {
			tA, tB = "laptop", "mouse"
		}
		if i >= 260 {
			cust = "c-18"
		}
		nm := fmt.Sprintf("q17-rand-%04d", i)
		randPool = append(randPool, makePlainLineGenericMock(nm, string(mkGen(i+1, cust, "2026-12-27", tA, tB, false, false)), "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
		randBG[nm] = true
	}
	// Marked sibling rows after unmarked rows in the pool.
	for j := 0; j < 4; j++ {
		nm := fmt.Sprintf("q17-rand-marked-%02d", j)
		m := makePlainLineGenericMock(nm, string(mkGen(500+j, "c-mark", "2026-12-27", "alpha", "beta", false, false)), "OK\n", recTS.Add(25*time.Second+time.Duration(j)*time.Millisecond), false)
		m.Noise = []string{`c-mark`}
		randPool = append(randPool, m)
		randBG[nm] = true
	}
	custs := []string{"c-17", "c-18", "c-mark", "c-99"}
	itemPairs := [][2]string{{"alpha", "beta"}, {"laptop", "mouse"}, {"unknownA", "unknownB"}}
	days := []string{"2026-12-28", "2026-12-28", "2026-12-28", "2019-01-02"}
	randCases := make([]q17Case, 0, 40)
	for k := 0; k < 40; k++ {
		c := custs[rng.Intn(len(custs))]
		ip := itemPairs[rng.Intn(len(itemPairs))]
		day := days[rng.Intn(len(days))]
		flipped := rng.Intn(2) == 1
		extra := rng.Intn(8) == 0
		randCases = append(randCases, q17Case{
			name: fmt.Sprintf("seed_%02d_%s_%s_%s", k, c, ip[0], day),
			raw:  mkGen(9500+k, c, day, ip[0], ip[1], flipped, extra),
		})
	}
	for _, outside := range []bool{true, false} {
		st := "open"
		if outside {
			st = "gap"
		}
		runParity(t, "gen-rand-marked-"+st, randPool, randBG, outside, randCases)
	}
}

// TestShapeBucket_B2_MarkedWriteTriedBeforeAllRefusals covers
// : when a marked write sits beside a spent or non-fitting
// unmarked sibling (including > 256 giant shapes and <= 256 small shapes,
// gap and open), tryMarkedWrite MUST run before refusing.
func TestShapeBucket_B2_MarkedWriteTriedBeforeAllRefusals(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	baseOpts := dynamicval.Options{
		RecordedAt: recTS.Add(21 * time.Second),
		Now:        liveNow,
	}
	sqlStmt := "INSERT INTO orders(cust, day, note) OUTPUT INSERTED.row_id VALUES (@p1, @p2, @p3)"
	paramDecl := "@p1 nvarchar(32),@p2 nvarchar(32),@p3 nvarchar(32)"
	dataResp := func(n int) []byte {
		return []byte(fmt.Sprintf("TDS_ROW_ID_%d", n))
	}

	for _, nRecs := range []int{200, 300} {
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(fmt.Sprintf("n%d_%s_spent_unmarked_sibling", nRecs, state), func(t *testing.T) {
				pool := make([]*models.Mock, 0, nRecs+2)
				bgNames := make(map[string]bool, nRecs+2)
				for i := 0; i < nRecs; i++ {
					cust := fmt.Sprintf("other-%03d", i)
					raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{cust, "2026-12-27", "std"})
					nm := fmt.Sprintf("b2-fill-%04d", i)
					pool = append(pool, makeBinaryGenericMock(nm, raw, dataResp(i+1), recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
					bgNames[nm] = true
				}
				// Customer "acme" has one unmarked data-bearing row and one
				// noise-marked row sharing the same shape (so n300 hits bigShape > 256).
				acmeUnmarkedRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-27", "v1"})
				mUnmarked := makeBinaryGenericMock("b2-acme-unmarked", acmeUnmarkedRaw, dataResp(9001), recTS.Add(22*time.Second))
				pool = append(pool, mUnmarked)
				bgNames[mUnmarked.Name] = true

				acmeMarkedRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-27", "v1"})
				mMarked := makeBinaryGenericMock("b2-acme-marked", acmeMarkedRaw, dataResp(9002), recTS.Add(22*time.Second+5*time.Millisecond))
				mMarked.Noise = []string{`^.*$`}
				pool = append(pool, mMarked)
				bgNames[mMarked.Name] = true

				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = liveNow
				claimFn := func(cand *models.Mock) bool {
					db.mu.Lock()
					defer db.mu.Unlock()
					if db.usedNames[cand.Name] {
						return false
					}
					db.usedNames[cand.Name] = true
					return true
				}

				live1 := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-28", "v1"})
				wCtx1, _ := withGenericShapeBucketStoreClaim(ctx, claimFn)
				m1, _, ref1, _, _, _, _ := matchOutsideChangedWritePool(wCtx1, zap.NewNop(), db, [][]byte{live1}, pool, !outside, "direct", "b2-1", nil, nil, baseOpts)
				if ref1 || m1 == nil {
					t.Fatalf("call 1: got m=%v ref=%v, want served", m1, ref1)
				}
				db.mu.Lock()
				db.usedNames[m1.Name] = true
				db.mu.Unlock()
				if nRecs > 256 && m1.Name != "b2-acme-unmarked" {
					t.Fatalf("call 1 (big shape): got %s, want b2-acme-unmarked before marked fallback", m1.Name)
				}

				// Call 2: unmarked "acme" row is spent; n300 hits the small-bucket
				// refusal (refuseOrMarkedWrite) and MUST serve b2-acme-marked.
				live2 := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-28", "v1"})
				wCtx2, _ := withGenericShapeBucketStoreClaim(ctx, claimFn)
				m2, _, ref2, _, _, _, _ := matchOutsideChangedWritePool(wCtx2, zap.NewNop(), db, [][]byte{live2}, pool, !outside, "direct", "b2-2", nil, nil, baseOpts)
				if ref2 || m2 == nil {
					t.Fatalf("call 2 (unmarked spent): got m=%v ref=%v, want served (B2)", m2, ref2)
				}
				if nRecs > 256 && m2.Name != "b2-acme-marked" {
					t.Fatalf("call 2 (big shape, unmarked spent): got %s, want b2-acme-marked (B2)", m2.Name)
				}
				if m1.Name == m2.Name {
					t.Fatalf("expected both unmarked and marked rows served across 2 calls, got duplicate %s", m1.Name)
				}
			})

			t.Run(fmt.Sprintf("n%d_%s_nonfitting_unmarked_sibling", nRecs, state), func(t *testing.T) {
				pool := make([]*models.Mock, 0, nRecs+2)
				bgNames := make(map[string]bool, nRecs+2)
				for i := 0; i < nRecs; i++ {
					cust := fmt.Sprintf("other-%03d", i)
					raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{cust, "2026-12-27", "std"})
					nm := fmt.Sprintf("b2nf-fill-%04d", i)
					pool = append(pool, makeBinaryGenericMock(nm, raw, dataResp(i+1), recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
					bgNames[nm] = true
				}
				// Unmarked "acme" row has note="oldnote" (does not fit "newnote");
				// marked row fits via noise mark.
				acmeUnmarkedRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-27", "oldnote"})
				mUnmarked := makeBinaryGenericMock("b2nf-acme-unmarked", acmeUnmarkedRaw, dataResp(9101), recTS.Add(22*time.Second))
				pool = append(pool, mUnmarked)
				bgNames[mUnmarked.Name] = true

				acmeMarkedRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-27", "oldnote"})
				mMarked := makeBinaryGenericMock("b2nf-acme-marked", acmeMarkedRaw, dataResp(9102), recTS.Add(22*time.Second+5*time.Millisecond))
				mMarked.Noise = []string{`^.*$`}
				pool = append(pool, mMarked)
				bgNames[mMarked.Name] = true

				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = liveNow
				live := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-28", "newnote"})
				wCtx, _ := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
					db.mu.Lock()
					defer db.mu.Unlock()
					if db.usedNames[cand.Name] {
						return false
					}
					db.usedNames[cand.Name] = true
					return true
				})
				m, _, ref, _, _, _, _ := matchOutsideChangedWritePool(wCtx, zap.NewNop(), db, [][]byte{live}, pool, !outside, "direct", "b2nf", nil, nil, baseOpts)
				if ref || m == nil || m.Name != "b2nf-acme-marked" {
					t.Fatalf("non-fitting unmarked sibling: got m=%v ref=%v, want b2nf-acme-marked (B2)", m, ref)
				}
			})

			t.Run(fmt.Sprintf("n%d_%s_offclock_date_marked_sibling", nRecs, state), func(t *testing.T) {
				pool := make([]*models.Mock, 0, nRecs+2)
				bgNames := make(map[string]bool, nRecs+2)
				for i := 0; i < nRecs; i++ {
					cust := fmt.Sprintf("other-%03d", i)
					raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{cust, "2026-12-27", "std"})
					nm := fmt.Sprintf("b2dt-fill-%04d", i)
					pool = append(pool, makeBinaryGenericMock(nm, raw, dataResp(i+1), recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
					bgNames[nm] = true
				}
				acmeUnmarkedRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-27", "v1"})
				mUnmarked := makeBinaryGenericMock("b2dt-acme-unmarked", acmeUnmarkedRaw, dataResp(9201), recTS.Add(22*time.Second))
				pool = append(pool, mUnmarked)
				bgNames[mUnmarked.Name] = true

				acmeMarkedRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2026-12-27", "v1"})
				mMarked := makeBinaryGenericMock("b2dt-acme-marked", acmeMarkedRaw, dataResp(9202), recTS.Add(22*time.Second+5*time.Millisecond))
				mMarked.Noise = []string{`^.*$`}
				pool = append(pool, mMarked)
				bgNames[mMarked.Name] = true

				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = liveNow
				// Off-clock 2019 date hits ProbeDateDayRangeComplete refusal ->
				// refuseOrMarkedWrite MUST try and serve b2dt-acme-marked.
				live := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"acme", "2019-01-02", "v1"})
				wCtx, _ := withGenericShapeBucketStoreClaim(ctx, func(cand *models.Mock) bool {
					db.mu.Lock()
					defer db.mu.Unlock()
					if db.usedNames[cand.Name] {
						return false
					}
					db.usedNames[cand.Name] = true
					return true
				})
				m, _, ref, _, _, _, _ := matchOutsideChangedWritePool(wCtx, zap.NewNop(), db, [][]byte{live}, pool, !outside, "direct", "b2dt", nil, nil, baseOpts)
				if ref || m == nil || m.Name != "b2dt-acme-marked" {
					t.Fatalf("off-clock date marked sibling: got m=%v ref=%v, want b2dt-acme-marked (B2)", m, ref)
				}
			})
		}
	}
}

// TestShapeBucket_B3_WrappedObjectIDAndULIDInJSONListWrite covers
// : an EF Core-style data-returning insert carrying
// {"event":"created","links":["mongo/<new oid>"]} or "doc:<new ulid>" MUST
// treat the list slot as unsafe (via dynamicval.IsWrappedOrBareStructuredID)
// rather than hashing the app-made id as fixed text and refusing.
func TestShapeBucket_B3_WrappedObjectIDAndULIDInJSONListWrite(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	baseOpts := dynamicval.Options{
		RecordedAt: recTS.Add(21 * time.Second),
		Now:        liveNow,
	}
	sqlStmt := "INSERT INTO events(payload) OUTPUT INSERTED.id VALUES (@p1)"
	paramDecl := "@p1 nvarchar(256)"

	for _, tc := range []struct {
		name string
		rec1 string
		rec2 string
		live string
	}{
		{
			name: "mongo_objectid",
			rec1: `{"event":"created","links":["mongo/507f1f77bcf86cd799439011"]}`,
			rec2: `{"event":"created","links":["mongo/507f1f77bcf86cd799439012"]}`,
			live: `{"event":"created","links":["mongo/65f1a2b3c4d5e6f708192a3b"]}`,
		},
		{
			name: "doc_ulid",
			rec1: `{"event":"created","links":["doc:01ARZ3NDEKTSV4RRFFQ69G5FAV"]}`,
			rec2: `{"event":"created","links":["doc:01ARZ3NDEKTSV4RRFFQ69G5FAW"]}`,
			live: `{"event":"created","links":["doc:01HZY9K8M7N6P5Q4R3S2T1VWXY"]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p1 := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{tc.rec1})
			p2 := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{tc.rec2})
			livePkt := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{tc.live})
			pool := []*models.Mock{
				makeBinaryGenericMock("b3-rec-1", p1, []byte("ID_101"), recTS.Add(21*time.Second)),
				makeBinaryGenericMock("b3-rec-2", p2, []byte("ID_102"), recTS.Add(21*time.Second+10*time.Millisecond)),
			}
			bgNames := map[string]bool{"b3-rec-1": true, "b3-rec-2": true}
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, true)
			db.now = liveNow
			m, _, ref, _, _, _, _ := matchOutsideChangedWritePool(ctx, zap.NewNop(), db, [][]byte{livePkt}, pool, false, "direct", "b3-"+tc.name, nil, nil, baseOpts)
			if ref || m == nil {
				t.Fatalf("B3 %s: got m=%v ref=%v, want served (wrapped structured ID in JSON list must stay unsafe, not refused as fixed text)", tc.name, m, ref)
			}
		})
	}
}

func TestShapeBucket_M1_M2_NoiseMarkedReads(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC) // Sunday (dow=0)
	liveNow := recTS.Add(24 * time.Hour)                    // Monday (dow=1)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	baseOpts := dynamicval.Options{
		RecordedAt: recTS.Add(21 * time.Second),
		Now:        liveNow,
		AppZone:    time.UTC,
	}

	// M1: 16 recordings of another weekday (Sunday dow=0, 2026-12-27), one of
	// them of another id with a learned noise mark on the date field. Index ON,
	// 1 and 200 callers polling Monday (dow=1, 2026-12-28) for id=100 must NOT
	// let the 1 marked recording hide weekday retry.
	t.Run("m1_weekday_retry_not_hidden_by_marked_recording", func(t *testing.T) {
		sqlStmt := "SELECT val FROM dow_tbl WHERE id = @p1 AND dt = @p2 AND DATEPART(dw, dt) = @p3"
		paramDecl := "@p1 nvarchar(32),@p2 nvarchar(32),@p3 nvarchar(8)"
		mocks := make([]*models.Mock, 0, 17)
		bgNames := make(map[string]bool, 17)
		for i := 0; i < 16; i++ {
			id := fmt.Sprintf("rec-%03d", 100+i)
			dt, dow := "2026-12-27", "0"
			at := recTS.Add(21*time.Second + time.Duration(i)*time.Millisecond)
			if i >= 8 {
				dt, dow = "2026-12-26", "6"
				at = recTS.Add(-24*time.Hour + 21*time.Second + time.Duration(i)*time.Millisecond)
			}
			raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{id, dt, dow})
			resp := buildSharedScanTDSTabularData("own-" + id)
			nm := fmt.Sprintf("m1-dow-%02d", i)
			mocks = append(mocks, makeBinaryGenericMock(nm, raw, resp, at))
			bgNames[nm] = true
		}
		// 17th recording: another id with a learned noise mark on the date field.
		markedRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"rec-999", "2026-12-27", "0"})
		markedMock := makeBinaryGenericMock("m1-marked-999", markedRaw, buildSharedScanTDSTabularData("own-rec-999"), recTS.Add(22*time.Second))
		markedMock.Noise = []string{"^2026-12-27$"}
		mocks = append(mocks, markedMock)
		bgNames[markedMock.Name] = true

		for _, callers := range []int{1, 200} {
			t.Run(fmt.Sprintf("%dc", callers), func(t *testing.T) {
				db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
				liveRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"rec-100", "2026-12-28", "1"})
				var wg sync.WaitGroup
				gate := make(chan struct{})
				errs := make(chan string, callers)
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-gate
						handled, won := tryGenericShapeBucketGapRead(
							ctx, db, [][]byte{liveRaw}, mocks, nil, nil, nil, time.Time{}, false, baseOpts, "m1-test",
						)
						if !handled || won == nil || won.Name != "m1-dow-00" {
							got := "<nil>"
							if won != nil {
								got = won.Name
							}
							errs <- fmt.Sprintf("handled=%v won=%s want=m1-dow-00", handled, got)
						}
					}()
				}
				close(gate)
				wg.Wait()
				close(errs)
				for e := range errs {
					t.Fatalf("M1 (%dc) failed: %s", callers, e)
				}
			})
		}
	})

	// M2: 40 noise-marked recordings (> 32 giant bucket) of several tenants
	// (tenant-1..tenant-10), poll for tenant-7 with index ON (1 and 200 callers).
	// The index must NEVER hand out a marked recording without full comparison;
	// it must skip marked recordings and delegate to the slow path / shared
	// read scan so tenant-7 gets tenant-7's own recording.
	t.Run("m2_40_marked_multitenant_poll_tenant_7", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, 40)
		bgNames := make(map[string]bool, 40)
		for i := 0; i < 40; i++ {
			tenant := fmt.Sprintf("tenant-%d", (i%10)+1)
			req := fmt.Sprintf("READ own {\"tenant\":%q,\"day\":\"2026-12-27\",\"nonce\":\"n-%02d\"}\n", tenant, i)
			resp := fmt.Sprintf("VAL %s-ok\n", tenant)
			nm := fmt.Sprintf("m2-%s-%02d", tenant, i)
			m := makePlainLineGenericMock(nm, req, resp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false)
			m.Noise = []string{fmt.Sprintf("^n-%02d$", i)}
			mocks = append(mocks, m)
			bgNames[nm] = true
		}
		for _, callers := range []int{1, 200} {
			t.Run(fmt.Sprintf("%dc", callers), func(t *testing.T) {
				db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
				liveRaw := []byte("READ own {\"tenant\":\"tenant-7\",\"day\":\"2026-12-28\",\"nonce\":\"n-live\"}\n")
				var wg sync.WaitGroup
				gate := make(chan struct{})
				errs := make(chan string, callers)
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-gate
						handled, won := tryGenericShapeBucketGapRead(
							ctx, db, [][]byte{liveRaw}, mocks, nil, nil, nil, time.Time{}, false, baseOpts, "m2-test",
						)
						if handled && won != nil && !strings.HasPrefix(won.Name, "m2-tenant-7-") {
							errs <- fmt.Sprintf("index handed out wrong tenant without full compare: %s", won.Name)
							return
						}
						if handled && won == nil {
							errs <- "index wrongly refused 40-marked multitenant bucket instead of deferring to slow path"
						}
					}()
				}
				close(gate)
				wg.Wait()
				close(errs)
				for e := range errs {
					t.Fatalf("M2 (%dc) failed: %s", callers, e)
				}
			})
		}
	})

	// FA1: 40 AND 300 marked recordings, 200 callers with
	// never-recorded IDs + 200 callers with tenant-7, BOTH states (gap & open),
	// BOTH Generic JSON and SQL Server TDS. Never-recorded IDs must return
	// handled=true, won=nil (NO slow path, NO second pass); >256 marked uses
	// ONE shared batched pass via RunShapeBucketBatchedFallback; marked
	// recordings owned by another test must NEVER answer while a test is open.
	t.Run("r24_1928_40_and_300_marked_gap_and_open_gen_and_tds", func(t *testing.T) {
		sqlStmt := "SELECT val FROM tenant_tbl WHERE tenant = @p1 AND dt = @p2 AND nonce = @p3"
		paramDecl := "@p1 nvarchar(32),@p2 nvarchar(32),@p3 nvarchar(32)"
		for _, proto := range []string{"generic", "tds"} {
			for _, numMarked := range []int{40, 300} {
				for _, openState := range []bool{false, true} {
					stateName := "gap"
					if openState {
						stateName = "open"
					}
					t.Run(fmt.Sprintf("%s_marked%d_%s", proto, numMarked, stateName), func(t *testing.T) {
						const numUnmarked = 300
						mocks := make([]*models.Mock, 0, numUnmarked+numMarked+1)
						bgNames := make(map[string]bool, numUnmarked+numMarked+1)
						alphaTag := func(prefix string, idx int) string {
							a := byte('a' + (idx/26)%26)
							b := byte('a' + idx%26)
							return fmt.Sprintf("%s_%c%c", prefix, a, b)
						}
						for i := 0; i < numUnmarked; i++ {
							tn := alphaTag("unmarked", i)
							nm := fmt.Sprintf("mk-unm-%s-%d-%04d", proto, numMarked, i)
							at := recTS.Add(21*time.Second + time.Duration(i)*time.Millisecond)
							var m *models.Mock
							if proto == "tds" {
								raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{tn, "2026-12-27", "fixed"})
								m = makeBinaryGenericMock(nm, raw, buildSharedScanTDSTabularData("own-"+tn), at)
							} else {
								req := fmt.Sprintf("READ own {\"tenant\":%q,\"day\":\"2026-12-27\",\"nonce\":\"fixed\"}\n", tn)
								m = makePlainLineGenericMock(nm, req, fmt.Sprintf("VAL %s\n", tn), at, false)
							}
							mocks = append(mocks, m)
							bgNames[nm] = true
						}
						// Add an earlier marked recording of tenant-7 OWNED by test-1
						// (reqTS + 15s inside test-1 window 10s..20s): while test-2 is
						// open, this recording MUST NEVER answer (17:38 + 17:48).
						otherTestName := fmt.Sprintf("mk-other-test1-%s-%d", proto, numMarked)
						var otherMock *models.Mock
						if proto == "tds" {
							raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"tenant_seven", "2026-12-27", "n-other"})
							otherMock = makeBinaryGenericMock(otherTestName, raw, buildSharedScanTDSTabularData("WRONG-OTHER-TEST"), recTS.Add(15*time.Second))
						} else {
							req := "READ own {\"tenant\":\"tenant_seven\",\"day\":\"2026-12-27\",\"nonce\":\"n-other\"}\n"
							otherMock = makePlainLineGenericMock(otherTestName, req, "VAL WRONG-OTHER-TEST\n", recTS.Add(15*time.Second), false)
						}
						otherMock.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
						otherMock.TestModeInfo.IsFiltered = true
						otherMock.Noise = []string{"^n-other$"}
						mocks = append(mocks, otherMock)

						tenantNames := []string{
							"tenant_one", "tenant_two", "tenant_three", "tenant_four", "tenant_five",
							"tenant_six", "tenant_seven", "tenant_eight", "tenant_nine", "tenant_ten",
						}
						for i := 0; i < numMarked; i++ {
							tenant := tenantNames[i%len(tenantNames)]
							nonce := fmt.Sprintf("n-%04d", i)
							nm := fmt.Sprintf("mk-mk-%s-%s-%04d", proto, tenant, i)
							at := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
							var m *models.Mock
							if proto == "tds" {
								raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{tenant, "2026-12-27", nonce})
								m = makeBinaryGenericMock(nm, raw, buildSharedScanTDSTabularData("own-"+tenant), at)
							} else {
								req := fmt.Sprintf("READ own {\"tenant\":%q,\"day\":\"2026-12-27\",\"nonce\":%q}\n", tenant, nonce)
								m = makePlainLineGenericMock(nm, req, fmt.Sprintf("VAL %s\n", tenant), at, false)
							}
							m.Noise = []string{"^" + nonce + "$"}
							mocks = append(mocks, m)
							bgNames[nm] = true
						}

						db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, !openState)
						mkLive := func(tenant string) []byte {
							if proto == "tds" {
								return buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{tenant, "2026-12-28", "n-live"})
							}
							return []byte(fmt.Sprintf("READ own {\"tenant\":%q,\"day\":\"2026-12-28\",\"nonce\":\"n-live\"}\n", tenant))
						}
						callOne := func(liveRaw []byte) (bool, *models.Mock) {
							if openState {
								h, _, chosen, _ := tryGenericShapeBucketOpenRead(ctx, db, [][]byte{liveRaw}, liveRaw, mocks, nil, nil, baseOpts, false)
								return h, chosen
							}
							return tryGenericShapeBucketGapRead(ctx, db, [][]byte{liveRaw}, mocks, nil, nil, nil, time.Time{}, true, baseOpts, "mk-1928")
						}

						// 200 concurrent callers with 200 distinct never-recorded IDs.
						resetGenericMarkedReadBatchedPasses()
						start := time.Now()
						var wg sync.WaitGroup
						gate := make(chan struct{})
						errs := make(chan string, 400)
						for c := 0; c < 200; c++ {
							wg.Add(1)
							go func(id int) {
								defer wg.Done()
								liveRaw := mkLive(alphaTag("never_rec", id))
								<-gate
								h, chosen := callOne(liveRaw)
								if !h || chosen != nil {
									errs <- fmt.Sprintf("never-rec-%04d: want handled=true chosen=nil (NO slow path), got h=%v chosen=%v", id, h, chosen)
								}
							}(c)
						}
						close(gate)
						wg.Wait()
						durNever := time.Since(start)
						passesNever := genericMarkedReadBatchedPasses.Load()

						// 200 concurrent callers polling tenant_seven.
						resetGenericMarkedReadBatchedPasses()
						startT7 := time.Now()
						gateT7 := make(chan struct{})
						wantPrefix := fmt.Sprintf("mk-mk-%s-tenant_seven-", proto)
						for c := 0; c < 200; c++ {
							wg.Add(1)
							go func() {
								defer wg.Done()
								liveRaw := mkLive("tenant_seven")
								<-gateT7
								h, chosen := callOne(liveRaw)
								if !h || chosen == nil || !strings.HasPrefix(chosen.Name, wantPrefix) {
									got := "<nil>"
									if chosen != nil {
										got = chosen.Name
									}
									errs <- fmt.Sprintf("tenant_seven: want handled=true prefix=%s, got h=%v chosen=%s", wantPrefix, h, got)
								}
							}()
						}
						close(gateT7)
						wg.Wait()
						durT7 := time.Since(startT7)
						passesT7 := genericMarkedReadBatchedPasses.Load()
						close(errs)
						for e := range errs {
							t.Fatal(e)
						}
						t.Logf("%s marked=%d %s: 200x never-rec=%v (batched_passes=%d), 200x tenant-7=%v (batched_passes=%d)",
							proto, numMarked, stateName, durNever, passesNever, durT7, passesT7)
						if numMarked > 256 && passesNever > 40 {
							t.Fatalf("expected <=40 shared batched passes for >256 marked never-rec, got %d", passesNever)
						}
						if numMarked > 256 && passesT7 >= 100 {
							t.Fatalf("expected <100 shared batched passes for >256 marked tenant-7, got %d", passesT7)
						}
					})
				}
			}
		}
	})

	// B1 + FA1: OpenRead on >256 pool with 16 marked recordings + M1 weekday
	// retry alongside 40 marked recordings (>32).
	t.Run("r24_b1_open_big_pool_marked_and_fa1_m1_with_40_marked", func(t *testing.T) {
		sqlStmt := "SELECT val FROM dow_tbl WHERE id = @p1 AND dt = @p2 AND DATEPART(dw, dt) = @p3"
		paramDecl := "@p1 nvarchar(32),@p2 nvarchar(32),@p3 nvarchar(8)"
		mocks := make([]*models.Mock, 0, 340)
		bgNames := make(map[string]bool, 340)
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("rec-%03d", 100+i)
			dt, dow := "2026-12-27", "0"
			at := recTS.Add(21*time.Second + time.Duration(i)*time.Millisecond)
			if i >= 150 {
				dt, dow = "2026-12-26", "6"
				at = recTS.Add(-24*time.Hour + 21*time.Second + time.Duration(i)*time.Millisecond)
			}
			nm := fmt.Sprintf("fa1-dow-%03d", i)
			raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{id, dt, dow})
			mocks = append(mocks, makeBinaryGenericMock(nm, raw, buildSharedScanTDSTabularData("own-"+id), at))
			bgNames[nm] = true
		}
		for i := 0; i < 40; i++ {
			id := fmt.Sprintf("mk-id-%02d", i)
			nm := fmt.Sprintf("fa1-marked-%02d", i)
			raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{id, "2026-12-27", "0"})
			m := makeBinaryGenericMock(nm, raw, buildSharedScanTDSTabularData("own-"+id), recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond))
			m.Noise = []string{"^2026-12-27$"}
			mocks = append(mocks, m)
			bgNames[nm] = true
		}
		db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, false)
		// FA1: weekday retry on rec-100 (Monday dow=1 vs Sunday dow=0) succeeds
		// in O(1) even alongside 40 marked recordings.
		liveWD := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"rec-100", "2026-12-28", "1"})
		if h, _, chosen, _ := tryGenericShapeBucketOpenRead(ctx, db, [][]byte{liveWD}, liveWD, mocks, nil, nil, baseOpts, false); !h || chosen == nil || chosen.Name != "fa1-dow-000" {
			t.Fatalf("FA1 OpenRead M1 with 40 marked: want fa1-dow-000, got h=%v chosen=%v", h, chosen)
		}
		// B1: OpenRead for marked recording mk-id-07 on >256 pool must NOT
		// hard-refuse at:2689 -- must serve fa1-marked-07.
		liveMk := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"mk-id-07", "2026-12-28", "1"})
		if h, _, chosen, _ := tryGenericShapeBucketOpenRead(ctx, db, [][]byte{liveMk}, liveMk, mocks, nil, nil, baseOpts, false); !h || chosen == nil || chosen.Name != "fa1-marked-07" {
			t.Fatalf("B1 OpenRead marked on >256 pool: want fa1-marked-07, got h=%v chosen=%v", h, chosen)
		}
	})

	// B2: Recorded-UUID TDS GapRead on >256 pool hitting WindowEnded (matching
	// recording sits past #64 non-fitting siblings) must NOT hard-refuse at:2382.
	t.Run("r24_b2_recorded_uuid_tds_gap_read_window_ended", func(t *testing.T) {
		sqlStmt := "SELECT val FROM uuid_tbl WHERE id = @p1 AND dt = @p2"
		paramDecl := "@p1 nvarchar(64),@p2 nvarchar(32)"
		recUUID := "e3a19c20-1a2b-43c4-95e6-123456789abc"
		mocks := make([]*models.Mock, 0, 300)
		bgNames := make(map[string]bool, 300)
		for i := 0; i < 300; i++ {
			day := "2020-01-01"
			at := recTS.Add(-365 * 24 * time.Hour)
			if i == 150 {
				day = "2026-12-27"
				at = recTS.Add(21 * time.Second)
			}
			nm := fmt.Sprintf("b2-uuid-%04d", i)
			raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{recUUID, day})
			mocks = append(mocks, makeBinaryGenericMock(nm, raw, buildSharedScanTDSTabularData(fmt.Sprintf("val-%04d", i)), at))
			bgNames[nm] = true
		}
		db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, true)
		b2Opts := baseOpts
		b2Opts.IsKnownRecordedValue = func(v string) bool { return strings.EqualFold(v, recUUID) }
		liveRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{recUUID, "2026-12-28"})
		for _, callers := range []int{1, 200} {
			t.Run(fmt.Sprintf("%dc", callers), func(t *testing.T) {
				var wg sync.WaitGroup
				gate := make(chan struct{})
				errs := make(chan string, callers)
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-gate
						h, chosen := tryGenericShapeBucketGapRead(ctx, db, [][]byte{liveRaw}, mocks, nil, nil, nil, time.Time{}, false, b2Opts, "b2-winend")
						if !h || chosen == nil || chosen.Name != "b2-uuid-0150" {
							got := "<nil>"
							if chosen != nil {
								got = chosen.Name
							}
							errs <- fmt.Sprintf("want handled=true b2-uuid-0150, got h=%v chosen=%s", h, got)
						}
					}()
				}
				close(gate)
				wg.Wait()
				close(errs)
				for e := range errs {
					t.Fatal(e)
				}
			})
		}
	})

	// FA2: Open test with own rows, 1 caller x 300 reads on
	// a 300-mock background pool: verify median per-call latency < 5ms alongside
	// <= 2 candidate visits/call.
	t.Run("r24_fa2_open_test_1x300_median_latency", func(t *testing.T) {
		resetGenericCandidateVisitsForTest(true)
		defer resetGenericCandidateVisitsForTest(false)
		sqlStmt := "SELECT val FROM own_fast WHERE id = @p1 AND dt = @p2"
		paramDecl := "@p1 nvarchar(64),@p2 nvarchar(32)"
		const n = 300
		mocks := make([]*models.Mock, 0, n)
		bgNames := make(map[string]bool, n)
		uuids := make([]string, n)
		for i := 0; i < n; i++ {
			node := (uint64(i+1)*0x9e3779b1 + 0x123456789abc) & 0xffffffffffff
			uuids[i] = fmt.Sprintf("4b8d1f72-%04x-4%03x-9%03x-%012x", (i*37+0x1a2b)&0xffff, (i*13+0x3c4)&0xfff, (i*29+0x5e6)&0xfff, node)
			nm := fmt.Sprintf("fa2-own-%04d", i)
			raw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{uuids[i], "2026-12-27"})
			mocks = append(mocks, makeBinaryGenericMock(nm, raw, buildSharedScanTDSTabularData("own-"+uuids[i]), recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
			bgNames[nm] = true
		}
		db := newSharedWriteScanKeptMockDB(nil, mocks, bgNames, sched, 1, false)
		// Warm index once (outside per-call median), then measure 1x300.
		warmRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{uuids[0], "2026-12-28"})
		if h, _, chosen, _ := tryGenericShapeBucketOpenRead(ctx, db, [][]byte{warmRaw}, warmRaw, mocks, nil, nil, baseOpts, false); !h || chosen == nil {
			t.Fatalf("warm call failed: h=%v chosen=%v", h, chosen)
		}
		resetGenericCandidateVisitsForTest(true)
		durs := make([]time.Duration, n)
		for i := 0; i < n; i++ {
			liveRaw := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{uuids[i], "2026-12-28"})
			t0 := time.Now()
			h, _, chosen, _ := tryGenericShapeBucketOpenRead(ctx, db, [][]byte{liveRaw}, liveRaw, mocks, nil, nil, baseOpts, false)
			durs[i] = time.Since(t0)
			if !h || chosen == nil || chosen.Name != fmt.Sprintf("fa2-own-%04d", i) {
				t.Fatalf("call %d failed: h=%v chosen=%v", i, h, chosen)
			}
		}
		slices.Sort(durs)
		med := durs[n/2]
		visits := genericCandidateVisitsForTest.Load()
		t.Logf("open-test 1x300 reads: median=%v visits=%d (%.2f/call)", med, visits, float64(visits)/float64(n))
		if med > 5*time.Millisecond {
			t.Fatalf("expected median latency <= 5ms, got %v", med)
		}
		if visits > int64(n*2) {
			t.Fatalf("expected <= %d visits, got %d", n*2, visits)
		}
	})
}

func TestPollReads_DifferingAnswers_TableAndAllCells(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	pollUUID := "0195a874-b3e3-4153-a02b-96a2acbe1094"
	sqlNoDate := "SELECT val FROM own_tbl WHERE id = @p1"
	paramNoDate := "@p1 nvarchar(64)"
	sqlDated := "SELECT val FROM own_tbl WHERE id = @p1 AND day = @p2"
	paramDated := "@p1 nvarchar(64),@p2 nvarchar(32)"

	mkResp := func(i int, equal bool) string {
		if equal {
			return "own-same\n"
		}
		return fmt.Sprintf("own-ans-%04d\n", i+1)
	}
	mkPool := func(isTDS bool, withDate bool, nPoll int, equal bool) ([]*models.Mock, map[string]bool) {
		// Include 300 unrelated outside reads (>256 big-shape threshold) plus nPoll
		// recordings for pollUUID in Pause 1.
		pool := make([]*models.Mock, 0, 300+nPoll)
		bgNames := make(map[string]bool, 300+nPoll)
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
			nm := fmt.Sprintf("bg-other-%04d", i)
			ts := recTS.Add(21*time.Second + time.Duration(i)*time.Millisecond)
			if isTDS {
				var raw []byte
				if withDate {
					raw = buildTDSSpExecuteSQLListWriteRPC(sqlDated, paramDated, []string{uid, "2026-12-27"})
				} else {
					raw = buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{uid})
				}
				pool = append(pool, makeBinaryGenericMock(nm, raw, []byte(fmt.Sprintf("other-%d\n", i)), ts))
			} else {
				req := fmt.Sprintf("READ own %s\n", uid)
				if withDate {
					req = fmt.Sprintf("READ own %s 2026-12-27\n", uid)
				}
				pool = append(pool, makePlainLineGenericMock(nm, req, fmt.Sprintf("other-%d\n", i), ts, false))
			}
			bgNames[nm] = true
		}
		for i := 0; i < nPoll; i++ {
			nm := fmt.Sprintf("poll-rec-%04d", i)
			ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
			ans := mkResp(i, equal)
			if isTDS {
				var raw []byte
				if withDate {
					raw = buildTDSSpExecuteSQLListWriteRPC(sqlDated, paramDated, []string{pollUUID, "2026-12-27"})
				} else {
					raw = buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{pollUUID})
				}
				pool = append(pool, makeBinaryGenericMock(nm, raw, []byte(ans), ts))
			} else {
				req := fmt.Sprintf("READ own %s\n", pollUUID)
				if withDate {
					req = fmt.Sprintf("READ own %s 2026-12-27\n", pollUUID)
				}
				pool = append(pool, makePlainLineGenericMock(nm, req, ans, ts, false))
			}
			bgNames[nm] = true
		}
		return pool, bgNames
	}
	mkLive := func(isTDS bool, keyKind string) []byte {
		if isTDS {
			switch keyKind {
			case "uuid_nodate":
				return buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{pollUUID})
			case "uuid_rec_date":
				return buildTDSSpExecuteSQLListWriteRPC(sqlDated, paramDated, []string{pollUUID, "2026-12-27"})
			default:
				return buildTDSSpExecuteSQLListWriteRPC(sqlDated, paramDated, []string{pollUUID, "2026-12-28"})
			}
		}
		switch keyKind {
		case "uuid_nodate":
			return []byte(fmt.Sprintf("READ own %s\n", pollUUID))
		case "uuid_rec_date":
			return []byte(fmt.Sprintf("READ own %s 2026-12-27\n", pollUUID))
		default:
			return []byte(fmt.Sprintf("READ own %s 2026-12-28\n", pollUUID))
		}
	}
	respText := func(p []models.Payload) string {
		if len(p) == 0 || len(p[0].Message) == 0 {
			return ""
		}
		msg := p[0].Message[0]
		if msg.Type == binaryPayload {
			b, _ := base64.StdEncoding.DecodeString(msg.Data)
			return string(b)
		}
		return msg.Data
	}

	// Part 1: Exact 5-call poll stepping (1, 2, 3, 3, 3) across ALL 6 cells
	// (Generic + SQL Server) x (uuid_nodate, uuid_rec_date, uuid_today_date) x (gap, open).
	for _, proto := range []string{"generic", "tds"} {
		isTDS := proto == "tds"
		for _, keyKind := range []string{"uuid_nodate", "uuid_rec_date", "uuid_today_date"} {
			withDate := keyKind != "uuid_nodate"
			for _, state := range []string{"gap", "open"} {
				outside := state == "gap"
				t.Run(fmt.Sprintf("poll3_%s_%s_%s", proto, keyKind, state), func(t *testing.T) {
					pool, bgNames := mkPool(isTDS, withDate, 3, false)
					db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
					db.now = liveNow
					live := mkLive(isTDS, keyKind)
					want := []string{"own-ans-0001\n", "own-ans-0002\n", "own-ans-0003\n", "own-ans-0003\n", "own-ans-0003\n"}
					for call := 0; call < 5; call++ {
						ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
						if err != nil || !ok {
							t.Fatalf("call %d failed: ok=%v err=%v", call+1, ok, err)
						}
						got := respText(resp)
						if got != want[call] {
							t.Fatalf("call %d: got %q, want %q", call+1, got, want[call])
						}
					}
				})
			}
		}
	}

	// Part 2: Table matrix 1/2/40/300 recordings x equal/different x 1/200 callers x gap/open.
	for _, nPoll := range []int{1, 2, 40, 300} {
		for _, equal := range []bool{true, false} {
			for _, state := range []string{"gap", "open"} {
				outside := state == "gap"
				eqTag := "diff"
				if equal {
					eqTag = "equal"
				}
				t.Run(fmt.Sprintf("matrix_n%d_%s_%s_1c", nPoll, eqTag, state), func(t *testing.T) {
					pool, bgNames := mkPool(false, true, nPoll, equal)
					db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
					db.now = liveNow
					live := mkLive(false, "uuid_today_date")
					calls := min(nPoll+2, 6)
					if nPoll <= 40 {
						calls = nPoll + 2
					}
					for call := 0; call < calls; call++ {
						ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
						if err != nil || !ok {
							t.Fatalf("call %d failed: ok=%v err=%v", call+1, ok, err)
						}
						got := respText(resp)
						wantIdx := call
						if wantIdx >= nPoll {
							wantIdx = nPoll - 1
						}
						want := mkResp(wantIdx, equal)
						if got != want {
							t.Fatalf("call %d: got %q, want %q", call+1, got, want)
						}
					}
				})
				t.Run(fmt.Sprintf("matrix_n%d_%s_%s_200c", nPoll, eqTag, state), func(t *testing.T) {
					pool, bgNames := mkPool(false, true, nPoll, equal)
					db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
					db.now = liveNow
					live := mkLive(false, "uuid_today_date")
					var wg sync.WaitGroup
					var refused atomic.Int64
					start := make(chan struct{})
					for c := 0; c < 200; c++ {
						wg.Add(1)
						go func() {
							defer wg.Done()
							<-start
							ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
							if err != nil || !ok || len(resp) == 0 {
								refused.Add(1)
							}
						}()
					}
					close(start)
					wg.Wait()
					if r := refused.Load(); r != 0 {
						t.Fatalf("200 concurrent callers had %d refusals (want 0)", r)
					}
				})
			}
		}
	}
}

func TestBareReceiptWrite_GiantBucketSkippedAllReuse_200Callers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	// 40 recordings of tenant-other (unused) + 2 recordings of tenant-target (spent
	// after 2 calls) in a giant bare-receipt write bucket -> callers 3..200 hit
	// SkippedAll and must still reuse tenant-target's bare receipt without refusal.
	pool := make([]*models.Mock, 0, 42)
	bgNames := make(map[string]bool, 42)
	for i := 0; i < 40; i++ {
		nm := fmt.Sprintf("br-other-%03d", i)
		uid := fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i+1)
		pool = append(pool, makePlainLineGenericMock(nm, fmt.Sprintf("WRITE shedlock tenant-other %s 2026-12-27\n", uid), "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
		bgNames[nm] = true
	}
	for i := 0; i < 2; i++ {
		nm := fmt.Sprintf("br-target-%03d", i)
		uid := fmt.Sprintf("220e8400-e29b-41d4-a716-%012d", i+1)
		pool = append(pool, makePlainLineGenericMock(nm, fmt.Sprintf("WRITE shedlock tenant-target %s 2026-12-27\n", uid), "OK\n", recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond), false))
		bgNames[nm] = true
	}
	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run(state, func(t *testing.T) {
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
			db.now = liveNow
			var wg sync.WaitGroup
			var refused atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					uid := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", idx+1)
					live := []byte(fmt.Sprintf("WRITE shedlock tenant-target %s 2026-12-28\n", uid))
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
					if err != nil || !ok || len(resp) == 0 {
						refused.Add(1)
					}
				}(c)
			}
			close(start)
			wg.Wait()
			if r := refused.Load(); r != 0 {
				t.Fatalf("%s: 200 callers had %d refusals (want 0)", state, r)
			}
		})
	}
}

func TestListDigest_EmbeddedCalendarDateIsUndecided(t *testing.T) {
	// compact or separated calendar dates embedded in
	// list item strings must never be hashed as static list words, so a day
	// later never produces a new digest and never falsely refuses.
	dateItems := []string{
		"sales_20261228.csv",
		"export_20261228101530.gz",
		"sales_2026_12_28.csv",
		"report-2026-12-28.json",
		"archive/2026/12/28/batch",
	}
	for _, item := range dateItems {
		if sig, ok := canonicalStaticJSONArraySig([]any{item}); ok {
			t.Fatalf("item %q must be undecided (not hashed as static word), got sig=%q", item, sig)
		}
	}
	// Controls: real static words and non-date digits stay hashable as before.
	for _, stable := range []string{"lamp-7", "door-3", "sales_v2.csv", "sku_99999999"} {
		if _, ok := canonicalStaticJSONArraySig([]any{stable}); !ok {
			t.Fatalf("stable item %q should remain hashable", stable)
		}
	}
}

// TestPollReads_40Recordings_TwoAnswers_PresentPauseFirst
// - 20:52 #2 + 20:55 #2:
// (a) 40 equal recordings of one key across pauses 1..4 (20 x A in pauses 1-2,
// 20 x B in pauses 3-4); when first called 5 times in pause 3 (gap) or
// with test 4 open (open), both Generic and SQL Server TDS must answer B
// (the present pause) five times, never A.
// (b) a read recorded ONLY in a later pause (pause 4) and a read recorded ONLY
// in an earlier pause (pause 1) are still served in both states ("present
// pause first" never becomes "present pause only").
func TestPollReads_40Recordings_TwoAnswers_PresentPauseFirst(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
		{TestCase: "test-3", Start: recTS.Add(50 * time.Second), End: recTS.Add(60 * time.Second)},
		{TestCase: "test-4", Start: recTS.Add(70 * time.Second), End: recTS.Add(80 * time.Second)},
	})
	pollUUID := "550e8400-e29b-41d4-a716-446655440040"
	laterOnlyUUID := "550e8400-e29b-41d4-a716-446655440041"
	earlierOnlyUUID := "550e8400-e29b-41d4-a716-446655440042"
	sqlNoDate := "SELECT val FROM own_tbl WHERE id = @p1"
	paramNoDate := "@p1 nvarchar(64)"
	respText := func(p []models.Payload) string {
		if len(p) == 0 || len(p[0].Message) == 0 {
			return ""
		}
		msg := p[0].Message[0]
		if msg.Type == binaryPayload {
			b, _ := base64.StdEncoding.DecodeString(msg.Data)
			return string(b)
		}
		return msg.Data
	}
	for _, isTDS := range []bool{false, true} {
		proto := "generic"
		if isTDS {
			proto = "mssql_tds"
		}
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(proto+"_"+state, func(t *testing.T) {
				pool := make([]*models.Mock, 0, 44)
				bgNames := make(map[string]bool, 44)
				// 10 recordings in each of pauses 1..4:
				// pause 1 (21s..22s) and pause 2 (41s..42s) -> ans-A
				// pause 3 (61s..62s) and pause 4 (81s..82s) -> ans-B
				pauseStarts := []time.Duration{21 * time.Second, 41 * time.Second, 61 * time.Second, 81 * time.Second}
				for pIdx, pStart := range pauseStarts {
					ans := "own-ans-A\n"
					if pIdx >= 2 {
						ans = "own-ans-B\n"
					}
					for i := 0; i < 10; i++ {
						nm := fmt.Sprintf("poll40-%s-p%d-%02d", proto, pIdx+1, i)
						ts := recTS.Add(pStart + time.Duration(i)*10*time.Millisecond)
						var m *models.Mock
						if isTDS {
							req := buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{pollUUID})
							req[6] = byte((pIdx*10+i)%250 + 1)
							m = makeBinaryGenericMock(nm, req, []byte(ans), ts)
						} else {
							m = makePlainLineGenericMock(nm, fmt.Sprintf("READ own %s\n", pollUUID), ans, ts, false)
						}
						pool = append(pool, m)
						bgNames[nm] = true
					}
				}
				// (b) Later-pause-only (pause 4) and earlier-pause-only (pause 1) reads.
				addSingle := func(nm, uid, ans string, at time.Duration) {
					ts := recTS.Add(at)
					if isTDS {
						req := buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{uid})
						req[6] = 0x11
						pool = append(pool, makeBinaryGenericMock(nm, req, []byte(ans), ts))
					} else {
						pool = append(pool, makePlainLineGenericMock(nm, fmt.Sprintf("READ own %s\n", uid), ans, ts, false))
					}
					bgNames[nm] = true
				}
				addSingle("only-earlier-"+proto, earlierOnlyUUID, "own-earlier\n", 22*time.Second)
				addSingle("only-later-"+proto, laterOnlyUUID, "own-later\n", 82*time.Second)

				// Pause 3 (between test-3 and test-4) OR test-4 open (nearest pause = 3).
				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, outside)
				db.now = recTS
				mkLive := func(uid string) []byte {
					if isTDS {
						live := buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{uid})
						live[6] = 0x77
						return live
					}
					return []byte(fmt.Sprintf("READ own %s\n", uid))
				}
				// (a) 40-poll: must answer present pause (B) five times.
				livePoll := mkLive(pollUUID)
				for call := 0; call < 5; call++ {
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{livePoll}, db)
					if err != nil || !ok {
						t.Fatalf("call %d: matched=%v err=%v, want own-ans-B", call+1, ok, err)
					}
					got := respText(resp)
					if got != "own-ans-B\n" {
						t.Fatalf("call %d: got %q, want %q (present pause 3)", call+1, got, "own-ans-B\n")
					}
				}
				// (b) Later-only and earlier-only reads MUST still be served.
				for _, tc := range []struct {
					name string
					uid  string
					want string
				}{
					{"earlier_only", earlierOnlyUUID, "own-earlier\n"},
					{"later_only", laterOnlyUUID, "own-later\n"},
				} {
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{mkLive(tc.uid)}, db)
					if err != nil || !ok {
						t.Fatalf("%s: matched=%v err=%v, want %q", tc.name, ok, err, tc.want)
					}
					if got := respText(resp); got != tc.want {
						t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
					}
				}
			})
		}
	}
}

// TestTDSPollReads_OpenTest_DifferingHeaders_RepeatsLast verifies that SQL
// Server TDS poll reads with varying TDS packet headers (hitting normalized
// read matching in open-test snapshot and non-snapshot paths) step 1,2,3,3,3
// rather than reverting to 1 on calls 4..5.
func TestTDSPollReads_OpenTest_DifferingHeaders_RepeatsLast(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	pollUUID := "550e8400-e29b-41d4-a716-446655440099"
	sqlDated := "SELECT val FROM own_tbl WHERE id = @p1 AND day = @p2"
	paramDated := "@p1 nvarchar(64),@p2 nvarchar(32)"
	pool := make([]*models.Mock, 0, 24)
	bgNames := make(map[string]bool, 24)
	// Add 20 unrelated TDS reads so len(cands) >= 16 triggers sharedBgFastIndex.
	for i := 0; i < 20; i++ {
		nm := fmt.Sprintf("tds-bg-%02d", i)
		uid := fmt.Sprintf("00000000-0000-4000-a000-%012d", i+1)
		req := buildTDSSpExecuteSQLListWriteRPC(sqlDated, paramDated, []string{uid, "2026-12-27"})
		pool = append(pool, makeBinaryGenericMock(nm, req, []byte("other\n"), recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
		bgNames[nm] = true
	}
	wantAns := []string{"own-1\n", "own-2\n", "own-3\n"}
	for i, ans := range wantAns {
		nm := fmt.Sprintf("tds-poll-%d", i+1)
		req := buildTDSSpExecuteSQLListWriteRPC(sqlDated, paramDated, []string{pollUUID, "2026-12-27"})
		// Vary TDS RESETCONNECTION flag (bit 0x08 in byte[1]) as go-mssqldb does across pooled conns.
		if i%2 == 0 {
			req[1] |= 0x08
		}
		pool = append(pool, makeBinaryGenericMock(nm, req, []byte(ans), recTS.Add(22*time.Second+time.Duration(i)*10*time.Millisecond)))
		bgNames[nm] = true
	}
	db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, false)
	db.now = recTS
	live := buildTDSSpExecuteSQLListWriteRPC(sqlDated, paramDated, []string{pollUUID, "2026-12-27"})
	live[1] |= 0x10 // RESETCONNECTIONSKIPTRAN differs from recorded byte[1] -> hits normalized TDS read path
	for call := 0; call < 5; call++ {
		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("call %d: matched=%v err=%v", call+1, ok, err)
		}
		raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		wantIdx := call
		if wantIdx >= len(wantAns) {
			wantIdx = len(wantAns) - 1
		}
		if string(raw) != wantAns[wantIdx] {
			t.Fatalf("call %d: got %q, want %q", call+1, string(raw), wantAns[wantIdx])
		}
	}
}

// TestGenericListWrite_MarkedAndUnmarked_FastRefuse_200Callers verifies
// 20:38 #3 + 20:44 #4: a Generic 500-recording LIST_BODY=1 + MARKS=5 pool with
// 24h-shifted dates and echo answers (wrote-<uuid>) refuses 200 concurrent
// changed writes in O(1) without walking all 500 recordings in
// findBinaryMatchFiltered (both gap and open).
func TestGenericListWrite_MarkedAndUnmarked_FastRefuse_200Callers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	pool := make([]*models.Mock, 0, 500)
	bgNames := make(map[string]bool, 500)
	for i := 0; i < 500; i++ {
		nm := fmt.Sprintf("gen-listw-%04d", i)
		uid := fmt.Sprintf("330e8400-e29b-41d4-a716-%012d", i+1)
		req := fmt.Sprintf(`WRITE log %s 2026-12-27 {"items":[{"sku":"sku-a","qty":1},{"sku":"sku-b","qty":2}]}`+"\n", uid)
		resp := fmt.Sprintf("wrote-%s\n", uid)
		m := makePlainLineGenericMock(nm, req, resp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false)
		if i < 5 {
			// Mirror mark5_any.py noise marks on 5 writes.
			m.Noise = []string{fmt.Sprintf("^%s$", uid)}
		}
		pool = append(pool, m)
		bgNames[nm] = true
	}
	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run(state, func(t *testing.T) {
			testPool := pool
			testBg := bgNames
			if outside {
				// Gap without date: parent RefuseUnknownUUID + marked-write hiding
				// refuse 200 concurrent unknown-UUID list writes in O(1).
				testPool = make([]*models.Mock, 0, 500)
				testBg = make(map[string]bool, 500)
				for i := 0; i < 500; i++ {
					nm := fmt.Sprintf("gen-listw-nd-%04d", i)
					uid := fmt.Sprintf("330e8400-e29b-41d4-a716-%012d", i+1)
					req := fmt.Sprintf(`WRITE log %s {"items":[{"sku":"sku-a","qty":1},{"sku":"sku-b","qty":2}]}`+"\n", uid)
					resp := fmt.Sprintf("wrote-%s\n", uid)
					m := makePlainLineGenericMock(nm, req, resp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false)
					if i < 5 {
						m.Noise = []string{fmt.Sprintf("^%s$", uid)}
					}
					testPool = append(testPool, m)
					testBg[nm] = true
				}
			}
			var ownFiltered []*models.Mock
			if !outside {
				// Mirror an open test that has already answered its own write of
				// this shape before 200 concurrent unknown-UUID writes arrive.
				ownUID := "770e8400-e29b-41d4-a716-000000000001"
				ownReq := fmt.Sprintf(`WRITE log %s 2026-12-27 {"items":[{"sku":"sku-a","qty":1},{"sku":"sku-b","qty":2}]}`+"\n", ownUID)
				ownResp := fmt.Sprintf("wrote-%s\n", ownUID)
				ownFiltered = []*models.Mock{makePlainLineGenericMock("own-listw-1", ownReq, ownResp, recTS.Add(31*time.Second), true)}
			}
			db := newSharedWriteScanKeptMockDB(ownFiltered, testPool, testBg, sched, 1, outside)
			db.now = liveNow
			if !outside {
				ownLive := []byte(`WRITE log 770e8400-e29b-41d4-a716-000000000099 2026-12-28 {"items":[{"sku":"sku-a","qty":1},{"sku":"sku-b","qty":2}]}` + "\n")
				if ok, _, err := fuzzyMatch(ctx, logger, [][]byte{ownLive}, db); err != nil || !ok {
					t.Fatalf("open: expected own write to match before burst, got ok=%v err=%v", ok, err)
				}
			}
			resetGenericCandidateVisitsForTest(true)
			defer resetGenericCandidateVisitsForTest(false)
			var wg sync.WaitGroup
			var answered atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					uid := fmt.Sprintf("990e8400-e29b-41d4-a716-%012d", idx+1)
					var live []byte
					if outside {
						live = []byte(fmt.Sprintf(`WRITE log %s {"items":[{"sku":"sku-a","qty":1},{"sku":"sku-b","qty":2}]}`+"\n", uid))
					} else {
						// Open test after own write answered: refused by echo guard.
						live = []byte(fmt.Sprintf(`WRITE log %s 2026-12-28 {"items":[{"sku":"sku-a","qty":1},{"sku":"sku-b","qty":2}]}`+"\n", uid))
					}
					ok, _, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
					if err == nil && ok {
						answered.Add(1)
					}
				}(c)
			}
			close(start)
			wg.Wait()
			if a := answered.Load(); a != 0 {
				t.Fatalf("%s: expected 0/200 answered on unknown-UUID echo writes, got %d", state, a)
			}
			visits := genericCandidateVisitsForTest.Load()
			// With O(1) RefuseUnknownUUID + marked-write hiding, 200 callers
			// only inspect the 5 marked writes (<= 1,000 visits), never walking
			// all 500 recordings in findBinaryMatchFiltered (200,000+ visits).
			if visits > 5000 {
				t.Fatalf("%s: candidate visits=%d (want <= 5000; 200 callers walked full pool!)", state, visits)
			}
		})
	}
}

// TestExactRecordedCallsAllPauses_GenericAndMSSQL_GapAndOpen covers
// 21:12, 21:13, and 21:16: byte-for-byte recorded calls (reads AND writes,
// 9 app-own + 20 generated across pauses 1..9) MUST be served from ALL pauses
// in BOTH gap (after test 3, day+1 clock shift) and open (test 2 open),
// including pauses evicted from resident RAM into RecordedSet, while NEVER
// serving another test's own recording.
func TestExactRecordedCallsAllPauses_GenericAndMSSQL_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour) // DAY=2026-12-28, NOWDAY=2026-12-29
	windows := make([]models.TestWindow, 10)
	for i := 0; i < 10; i++ {
		st := recTS.Add(time.Duration(i*20+10) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}
	sched := models.NewWindowSchedule(windows)

	// TDS bare-receipt DONE packet (1 row affected, no result set).
	tdsDoneReceipt := []byte{
		0x04, 0x01, 0x00, 0x15, 0x00, 0x00, 0x01, 0x00,
		0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	sqlRead := "SELECT val FROM own_tbl WHERE id = @p1 AND day = @p2"
	sqlWrite := "INSERT INTO log_tbl(id) SELECT @p1 WHERE '2026-12-28' = @p2"
	paramDecl := "@p1 nvarchar(64),@p2 nvarchar(32)"

	type pauseItem struct {
		pause int
		isW   bool
		req   []byte
		want  string
		label string
	}
	respBytes := func(p []models.Payload) []byte {
		if len(p) == 0 || len(p[0].Message) == 0 {
			return nil
		}
		msg := p[0].Message[0]
		if msg.Type == binaryPayload {
			b, _ := base64.StdEncoding.DecodeString(msg.Data)
			return b
		}
		return []byte(msg.Data)
	}

	for _, isTDS := range []bool{false, true} {
		proto := "generic"
		if isTDS {
			proto = "mssql_tds"
		}
		for _, outside := range []bool{true, false} {
			state := "open_test2"
			curPause := 1 // test 2 open -> resident pauses 1..2, evicted 3..9
			residentMaxPause := 2
			if outside {
				state = "gap_after_test3"
				curPause = 3 // gap after test 3 -> resident pauses 1..3, evicted 4..9
				residentMaxPause = 3
			}
			t.Run(proto+"_"+state, func(t *testing.T) {
				var allRec []*models.Mock
				var resident []*models.Mock
				bgNames := make(map[string]bool)
				var items []pauseItem

				// Build 9 pauses (1..9): 1 app-own + 2 generated reads & writes per pause
				// (plus +1 on pauses 1 & 5 => 29 reads + 29 writes).
				genSeq := 0
				for p := 1; p <= 9; p++ {
					pTime := recTS.Add(time.Duration(p*20+2) * time.Second)
					genCount := 2
					if p == 1 || p == 5 {
						genCount = 3
					}
					for k := 0; k < 1+genCount; k++ {
						var rUID, wUID, tag string
						if k == 0 {
							rUID = fmt.Sprintf("15000000-0000-4000-a000-00000150000%d", p)
							wUID = fmt.Sprintf("16000000-0000-4000-a000-00000160000%d", p)
							tag = fmt.Sprintf("own-p%d", p)
						} else {
							genSeq++
							rUID = fmt.Sprintf("30000000-0000-4000-a000-%012d", 3000000+genSeq)
							wUID = fmt.Sprintf("20000000-0000-4000-a000-%012d", 2000000+genSeq)
							tag = fmt.Sprintf("gen-p%d-%d", p, k)
						}
						tsR := pTime.Add(time.Duration(k*20) * time.Millisecond)
						tsW := tsR.Add(5 * time.Millisecond)
						var mR, mW *models.Mock
						var reqR, reqW []byte
						wantR := fmt.Sprintf("own-%s\n", rUID)
						wantW := fmt.Sprintf("wrote-%s\n", wUID)
						if isTDS {
							reqR = buildTDSSpExecuteSQLListWriteRPC(sqlRead, paramDecl, []string{rUID, "2026-12-28"})
							reqW = buildTDSSpExecuteSQLListWriteRPC(sqlWrite, paramDecl, []string{wUID, "2026-12-28"})
							mR = makeBinaryGenericMock("r-"+tag, reqR, []byte(wantR), tsR)
							mW = makeBinaryGenericMock("w-"+tag, reqW, tdsDoneReceipt, tsW)
							wantW = string(tdsDoneReceipt)
						} else {
							reqR = []byte(fmt.Sprintf("READ own %s 2026-12-28\n", rUID))
							reqW = []byte(fmt.Sprintf("WRITE log %s 2026-12-28\n", wUID))
							mR = makePlainLineGenericMock("r-"+tag, string(reqR), wantR, tsR, false)
							mW = makePlainLineGenericMock("w-"+tag, string(reqW), wantW, tsW, false)
						}
						bgNames[mR.Name] = true
						bgNames[mW.Name] = true
						allRec = append(allRec, mR, mW)
						if p <= residentMaxPause {
							resident = append(resident, mR, mW)
						}
						items = append(items,
							pauseItem{pause: p, isW: false, req: reqR, want: wantR, label: "read-" + tag},
							pauseItem{pause: p, isW: true, req: reqW, want: wantW, label: "write-" + tag},
						)
					}
				}
				// Add another test's own recording (inside test-5 window, NOT in bgNames):
				// MUST NEVER be served in either gap or open test-2!
				otherTestUID := "99999999-0000-4000-a000-000000000005"
				var otherReq []byte
				var otherMock *models.Mock
				otherTS := recTS.Add(95 * time.Second) // inside test-5 [90s..100s]
				if isTDS {
					otherReq = buildTDSSpExecuteSQLListWriteRPC(sqlWrite, paramDecl, []string{otherTestUID, "2026-12-28"})
					otherMock = makeBinaryGenericMock("other-test5-write", otherReq, tdsDoneReceipt, otherTS)
					otherMock.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				} else {
					otherReq = []byte(fmt.Sprintf("WRITE log %s 2026-12-28\n", otherTestUID))
					otherMock = makePlainLineGenericMock("other-test5-write", string(otherReq), "wrote-"+otherTestUID+"\n", otherTS, true)
				}
				allRec = append(allRec, otherMock)

				db := newSharedWriteScanKeptMockDB(nil, resident, bgNames, sched, curPause, outside)
				db.now = liveNow
				db.setRecordedSet(allRec)

				// Every exact recorded read and write across pauses 1..9 MUST be answered.
				for _, it := range items {
					live := append([]byte(nil), it.req...)
					if isTDS && it.pause%2 == 0 {
						// Mirror go-mssqldb connection-pool RESETCONNECTION flag toggling.
						live[1] |= 0x08
					}
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
					if err != nil || !ok {
						t.Fatalf("%s (pause %d, write=%v): got ok=%v err=%v, want exact answer",
							it.label, it.pause, it.isW, ok, err)
					}
					got := string(respBytes(resp))
					if got != it.want {
						t.Fatalf("%s (pause %d, write=%v): got %q, want %q",
							it.label, it.pause, it.isW, got, it.want)
					}
				}
				// Another test's own recording MUST be refused.
				if ok, _, _ := fuzzyMatch(ctx, logger, [][]byte{otherReq}, db); ok {
					t.Fatalf("another test's own recording (%s) was wrongly served!", otherMock.Name)
				}
			})
		}
	}
}

// TestGenericChangedWriteBetweenTests_200vs300_SameVerdict
// a brand-new everyday write between tests (new UUID, today's date, recorded
// answer "wrote-<id>") MUST get the exact same verdict at 200 recordings and
// at 300 recordings of the shape (confirmed with caller's own ID).
func TestGenericChangedWriteBetweenTests_200vs300_SameVerdict(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	liveUID := "fd67c8e0-d3f2-4122-a864-2a4c4c584700"
	liveReq := []byte(fmt.Sprintf("WRITE log %s 2026-12-29\n", liveUID))

	for _, count := range []int{9, 200, 300} {
		t.Run(fmt.Sprintf("recs_%d", count), func(t *testing.T) {
			pool := make([]*models.Mock, 0, count)
			bgNames := make(map[string]bool, count)
			for i := 0; i < count; i++ {
				uid := fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i+1)
				nm := fmt.Sprintf("gen-evw-%04d", i)
				req := fmt.Sprintf("WRITE log %s 2026-12-28\n", uid)
				resp := fmt.Sprintf("wrote-%s\n", uid)
				m := makePlainLineGenericMock(nm, req, resp, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false)
				pool = append(pool, m)
				bgNames[nm] = true
			}
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, true)
			db.now = liveNow
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{liveReq}, db)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("count=%d: matched=%v err=%v, want confirmed write", count, ok, err)
			}
			got := resp[0].Message[0].Data
			if !strings.HasPrefix(got, "wrote-") {
				t.Fatalf("count=%d: got %q, want wrote-* confirmation", count, got)
			}
		})
	}
}

// TestExactOtherPauseBeatsMarkedPresentPause
// between tests, an exact unmarked recording in another pause (pause 1)
// MUST beat a noise-marked recording in the present pause (pause 3).
func TestExactOtherPauseBeatsMarkedPresentPause(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
		{TestCase: "test-3", Start: recTS.Add(50 * time.Second), End: recTS.Add(60 * time.Second)},
		{TestCase: "test-4", Start: recTS.Add(70 * time.Second), End: recTS.Add(80 * time.Second)},
	})
	exactUID := "11111111-1111-4111-a111-111111111111"
	markedUID := "22222222-2222-4222-a222-222222222222"
	mExactP1 := makePlainLineGenericMock("exact-p1", fmt.Sprintf("READ own %s\n", exactUID), "own-exact-p1\n", recTS.Add(21*time.Second), false)
	mMarkedP3 := makePlainLineGenericMock("marked-p3", fmt.Sprintf("READ own %s\n", markedUID), "own-wrong-marked-p3\n", recTS.Add(61*time.Second), false)
	mMarkedP3.Noise = []string{fmt.Sprintf("^%s$", markedUID)}
	pool := []*models.Mock{mExactP1, mMarkedP3}
	bgNames := map[string]bool{mExactP1.Name: true, mMarkedP3.Name: true}
	db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, true)
	db.now = recTS
	ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s\n", exactUID))}, db)
	if err != nil || !ok || len(resp) == 0 {
		t.Fatalf("matched=%v err=%v, want exact-p1", ok, err)
	}
	if got := resp[0].Message[0].Data; got != "own-exact-p1\n" {
		t.Fatalf("got %q, want %q (exact unmarked in pause 1 must beat marked in present pause 3)", got, "own-exact-p1\n")
	}
}

// TestMarkedRowNeverStealsLaterPauseOrOtherTestID
// 21:31 #3 + 21:35 #3 + 21:39: with > 256 rows of the shape AND a day in the
// body, verifies ALL four rows in BOTH gap and open states:
//
//	(a) short id 42 marked in pause 3, 43 recorded in pause 4 (yesterday),
//	 live 43 with TODAY's date: marked row steps aside (43 gets pause 4 or
//	 refuses if only inside another test);
//	(b) id 77 equal, marked host worker-1, live worker-2 where worker-2 was
//	 recorded with id 78: marked row ANSWERS in both gap and open;
//	(c) UUID in pause 4 (evicted) gets pause 4 exact answer; UUID only inside
//	 test 5 is refused (never stolen by marked pause-3 row);
//	(d) brand-new ID recorded nowhere: marked row ANSWERS as today.
func TestMarkedRowNeverStealsLaterPauseOrOtherTestID(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour) // DAY=2026-12-28, NOWDAY=2026-12-29
	windows := make([]models.TestWindow, 6)
	for i := 0; i < 6; i++ {
		st := recTS.Add(time.Duration(i*20+10) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}
	sched := models.NewWindowSchedule(windows)
	markedUID := "22222222-2222-4222-a222-000000000003"
	laterPauseUID := "44444444-4444-4444-a444-000000000004"
	otherTestUID := "55555555-5555-4555-a555-000000000005"
	brandNewUID := "77777777-7777-4777-a777-000000000099"

	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run("uuid_day_gt256_"+state, func(t *testing.T) {
			resident := make([]*models.Mock, 0, 282)
			allRec := make([]*models.Mock, 0, 285)
			bgNames := make(map[string]bool, 285)
			// 280 (> 256) unmarked recordings of the same shape WITH day in body.
			for i := 0; i < 280; i++ {
				uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
				nm := fmt.Sprintf("fill-p%d-%03d", (i%3)+1, i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				m := makePlainLineGenericMock(nm, fmt.Sprintf("READ own %s 2026-12-28\n", uid), fmt.Sprintf("own-fill-%03d\n", i), ts, false)
				resident = append(resident, m)
				allRec = append(allRec, m)
				bgNames[nm] = true
			}
			mMarkedP3 := makePlainLineGenericMock("marked-p3", fmt.Sprintf("READ own %s 2026-12-28\n", markedUID), "own-marked-p3\n", recTS.Add(62*time.Second), false)
			mMarkedP3.Noise = []string{fmt.Sprintf("^%s$", markedUID)}
			mLaterP4 := makePlainLineGenericMock("exact-p4", fmt.Sprintf("READ own %s 2026-12-28\n", laterPauseUID), "own-exact-p4\n", recTS.Add(82*time.Second), false)
			mOtherT5 := makePlainLineGenericMock("other-test5", fmt.Sprintf("READ own %s 2026-12-28\n", otherTestUID), "own-secret-test5\n", recTS.Add(95*time.Second), true)

			resident = append(resident, mMarkedP3)
			allRec = append(allRec, mMarkedP3, mLaterP4, mOtherT5)
			bgNames[mMarkedP3.Name] = true
			bgNames[mLaterP4.Name] = true
			db := newSharedWriteScanKeptMockDB(nil, resident, bgNames, sched, 3, outside)
			db.now = liveNow
			db.setRecordedSet(allRec)

			// (c1) Later-pause UUID (pause 4, exact recorded date) gets pause-4 exact answer.
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-28\n", laterPauseUID))}, db)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "own-exact-p4\n" {
				t.Fatalf("%s later pause 4: ok=%v err=%v resp=%v, want own-exact-p4", state, ok, err, resp)
			}
			// (c2) Other-test UUID (test 5, both recorded date AND today's date) MUST be refused.
			for _, day := range []string{"2026-12-28", "2026-12-29"} {
				if okOther, respOther, _ := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s %s\n", otherTestUID, day))}, db); okOther {
					t.Fatalf("%s other-test UUID (day=%s) was wrongly served %v (must refuse)", state, day, respOther)
				}
			}
			// (d) Brand-NEW UUID recorded nowhere: marked row ANSWERS.
			okNew, respNew, errNew := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-28\n", brandNewUID))}, db)
			if errNew != nil || !okNew || len(respNew) == 0 || respNew[0].Message[0].Data != "own-marked-p3\n" {
				t.Fatalf("%s counter-row new UUID: ok=%v err=%v resp=%v, want own-marked-p3", state, okNew, errNew, respNew)
			}
		})

		// (a) Short ID 42 marked in pause 3, 43 recorded in pause 4 (yesterday)
		// and 44 recorded only inside test 5, asked with TODAY's date (2026-12-29):
		// marked row MUST step aside for 43 and 44 (never giving 42's answer!).
		t.Run("short_id_42_43_today_"+state, func(t *testing.T) {
			resident := make([]*models.Mock, 0, 270)
			allRec := make([]*models.Mock, 0, 275)
			bgNames := make(map[string]bool, 275)
			for i := 0; i < 265; i++ {
				nm := fmt.Sprintf("short-fill-%03d", i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				m := makePlainLineGenericMock(nm, fmt.Sprintf("READ own %d 2026-12-28\n", 1000+i), fmt.Sprintf("own-%d\n", 1000+i), ts, false)
				resident = append(resident, m)
				allRec = append(allRec, m)
				bgNames[nm] = true
			}
			m42 := makePlainLineGenericMock("short-42-marked", "READ own 42 2026-12-28\n", "own-42-marked\n", recTS.Add(62*time.Second), false)
			m42.Noise = []string{"^42$"}
			m43 := makePlainLineGenericMock("short-43-p4", "READ own 43 2026-12-28\n", "own-43-p4\n", recTS.Add(82*time.Second), false)
			m44 := makePlainLineGenericMock("short-44-test5", "READ own 44 2026-12-28\n", "own-44-test5\n", recTS.Add(95*time.Second), true)
			resident = append(resident, m42)
			allRec = append(allRec, m42, m43, m44)
			bgNames[m42.Name] = true
			bgNames[m43.Name] = true

			db := newSharedWriteScanKeptMockDB(nil, resident, bgNames, sched, 3, outside)
			db.now = liveNow
			db.setRecordedSet(allRec)

			// Live 43 with TODAY's date: marked row 42 MUST step aside (never own-42-marked).
			if ok43, resp43, _ := fuzzyMatch(ctx, logger, [][]byte{[]byte("READ own 43 2026-12-29\n")}, db); ok43 && len(resp43) > 0 {
				if got := resp43[0].Message[0].Data; got == "own-42-marked\n" {
					t.Fatalf("%s short id 43 with today's date got marked row %q!", state, got)
				}
			}
			// Live 44 (recorded only inside test 5) with TODAY's date: MUST be refused.
			if ok44, resp44, _ := fuzzyMatch(ctx, logger, [][]byte{[]byte("READ own 44 2026-12-29\n")}, db); ok44 {
				t.Fatalf("%s short id 44 (inside test 5) with today's date was wrongly served %v", state, resp44)
			}
		})

		// (b) ID 77 equal, marked host worker-1, live worker-2 where worker-2
		// was recorded with ID 78: marked row MUST ANSWER in both gap and open.
		t.Run("marked_host_worker2_id77_answers_"+state, func(t *testing.T) {
			m77 := makePlainLineGenericMock("host-77-marked", "READ own 77 host=worker-1 2026-12-28\n", "own-77\n", recTS.Add(62*time.Second), false)
			m77.Noise = []string{"^worker-1$"}
			m78 := makePlainLineGenericMock("host-78-other", "READ own 78 host=worker-2 2026-12-28\n", "own-78\n", recTS.Add(82*time.Second), false)
			resident := []*models.Mock{m77}
			allRec := []*models.Mock{m77, m78}
			bgNames := map[string]bool{m77.Name: true, m78.Name: true}

			db := newSharedWriteScanKeptMockDB(nil, resident, bgNames, sched, 3, outside)
			db.now = recTS
			db.setRecordedSet(allRec)

			ok77, resp77, err77 := fuzzyMatch(ctx, logger, [][]byte{[]byte("READ own 77 host=worker-2 2026-12-28\n")}, db)
			if err77 != nil || !ok77 || len(resp77) == 0 || resp77[0].Message[0].Data != "own-77\n" {
				t.Fatalf("%s id=77 host=worker-2: ok=%v err=%v resp=%v, want own-77 (marked row MUST answer)", state, ok77, err77, resp77)
			}
		})

		// SQL Server MS-TDS: same 4 rows on TDS RPC
		// queries with > 256 rows of the shape and a day parameter.
		t.Run("mssql_tds_2139_2141_"+state, func(t *testing.T) {
			sqlQ := "SELECT val FROM own_tbl WHERE id = @p1 AND day = @p2"
			paramQ := "@p1 nvarchar(64),@p2 nvarchar(32)"
			sqlHost := "SELECT val FROM own_tbl WHERE id = @p1 AND host = @p2 AND day = @p3"
			paramHost := "@p1 nvarchar(64),@p2 nvarchar(64),@p3 nvarchar(32)"
			decodeResp := func(p []models.Payload) string {
				if len(p) == 0 || len(p[0].Message) == 0 {
					return ""
				}
				msg := p[0].Message[0]
				if msg.Type == binaryPayload {
					b, _ := base64.StdEncoding.DecodeString(msg.Data)
					return string(b)
				}
				return msg.Data
			}
			resident := make([]*models.Mock, 0, 270)
			allRec := make([]*models.Mock, 0, 276)
			bgNames := make(map[string]bool, 276)
			for i := 0; i < 265; i++ {
				uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
				nm := fmt.Sprintf("tds-fill-%03d", i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				req := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{uid, "2026-12-28"})
				m := makeBinaryGenericMock(nm, req, []byte(fmt.Sprintf("own-%03d\n", i)), ts)
				resident = append(resident, m)
				allRec = append(allRec, m)
				bgNames[nm] = true
			}
			// Marked short ID 42 in pause 3; unmarked 43 in pause 4; unmarked 44 inside test 5;
			// unmarked UUID in pause 4; unmarked UUID inside test 5.
			req42 := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{"42", "2026-12-28"})
			m42 := makeBinaryGenericMock("tds-42-marked", req42, []byte("own-tds-42-marked\n"), recTS.Add(62*time.Second))
			m42.Noise = []string{"^42$"}
			req43 := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{"43", "2026-12-28"})
			m43 := makeBinaryGenericMock("tds-43-p4", req43, []byte("own-tds-43-p4\n"), recTS.Add(82*time.Second))
			req44 := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{"44", "2026-12-28"})
			m44 := makeBinaryGenericMock("tds-44-t5", req44, []byte("own-tds-44-t5\n"), recTS.Add(95*time.Second))
			m44.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			reqP4U := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{laterPauseUID, "2026-12-28"})
			mP4U := makeBinaryGenericMock("tds-u-p4", reqP4U, []byte("own-tds-u-p4\n"), recTS.Add(83*time.Second))
			reqT5U := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{otherTestUID, "2026-12-28"})
			mT5U := makeBinaryGenericMock("tds-u-t5", reqT5U, []byte("own-tds-u-t5\n"), recTS.Add(96*time.Second))
			mT5U.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest

			resident = append(resident, m42)
			allRec = append(allRec, m42, m43, m44, mP4U, mT5U)
			bgNames[m42.Name] = true
			bgNames[m43.Name] = true
			bgNames[mP4U.Name] = true

			db := newSharedWriteScanKeptMockDB(nil, resident, bgNames, sched, 3, outside)
			db.now = liveNow
			db.setRecordedSet(allRec)

			// (a) Short ID 43 with TODAY's date: marked 42 MUST step aside.
			live43Today := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{"43", "2026-12-29"})
			if ok43, resp43, _ := fuzzyMatch(ctx, logger, [][]byte{live43Today}, db); ok43 {
				if got := decodeResp(resp43); got == "own-tds-42-marked\n" {
					t.Fatalf("mssql %s short id 43 today got marked row %q!", state, got)
				}
			}
			// (a2) Short ID 44 (only inside test 5) with TODAY's date: MUST be refused.
			live44Today := buildTDSSpExecuteSQLListWriteRPC(sqlQ, paramQ, []string{"44", "2026-12-29"})
			if ok44, resp44, _ := fuzzyMatch(ctx, logger, [][]byte{live44Today}, db); ok44 {
				t.Fatalf("mssql %s short id 44 (test 5) today wrongly served %q", state, decodeResp(resp44))
			}
			// (c1) Later pause 4 UUID (exact date): gets pause 4 exact answer.
			okP4, respP4, errP4 := fuzzyMatch(ctx, logger, [][]byte{reqP4U}, db)
			if errP4 != nil || !okP4 || decodeResp(respP4) != "own-tds-u-p4\n" {
				t.Fatalf("mssql %s later pause 4 UUID: ok=%v err=%v got=%q", state, okP4, errP4, decodeResp(respP4))
			}
			// (c2) Other test 5 UUID (recorded date & today): MUST be refused.
			if okT5, respT5, _ := fuzzyMatch(ctx, logger, [][]byte{reqT5U}, db); okT5 {
				t.Fatalf("mssql %s other-test UUID wrongly served %q", state, decodeResp(respT5))
			}
			// (b) ID 77 equal, marked host worker-1, live worker-2 (recorded with 78): marked row ANSWERS.
			req77 := buildTDSSpExecuteSQLListWriteRPC(sqlHost, paramHost, []string{"77", "worker-1", "2026-12-28"})
			m77 := makeBinaryGenericMock("tds-77-host", req77, []byte("own-tds-77\n"), recTS.Add(63*time.Second))
			m77.Noise = []string{"^worker-1$"}
			req78 := buildTDSSpExecuteSQLListWriteRPC(sqlHost, paramHost, []string{"78", "worker-2", "2026-12-28"})
			m78 := makeBinaryGenericMock("tds-78-host", req78, []byte("own-tds-78\n"), recTS.Add(84*time.Second))
			dbH := newSharedWriteScanKeptMockDB(nil, []*models.Mock{m77}, map[string]bool{m77.Name: true, m78.Name: true}, sched, 3, outside)
			dbH.now = recTS
			dbH.setRecordedSet([]*models.Mock{m77, m78})
			live77W2 := buildTDSSpExecuteSQLListWriteRPC(sqlHost, paramHost, []string{"77", "worker-2", "2026-12-28"})
			ok77, resp77, err77 := fuzzyMatch(ctx, logger, [][]byte{live77W2}, dbH)
			if err77 != nil || !ok77 || decodeResp(resp77) != "own-tds-77\n" {
				t.Fatalf("mssql %s id=77 host=worker-2: ok=%v err=%v got=%q, want own-tds-77", state, ok77, err77, decodeResp(resp77))
			}
		})
	}
}

// TestPollReads_4500Recordings_TwoAnswers_PresentPauseFirst covers
// 21:10 #2: 4,500 equal polls with two answers (2,250 A in pauses 1-2, 2,250 B
// in pauses 3-4) MUST answer present-pause B five times in BOTH gap and open
// for BOTH Generic and SQL Server TDS.
func TestPollReads_4500Recordings_TwoAnswers_PresentPauseFirst(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
		{TestCase: "test-3", Start: recTS.Add(50 * time.Second), End: recTS.Add(60 * time.Second)},
		{TestCase: "test-4", Start: recTS.Add(70 * time.Second), End: recTS.Add(80 * time.Second)},
	})
	pollUUID := "660e8400-e29b-41d4-a716-446655444500"
	sqlNoDate := "SELECT val FROM own_tbl WHERE id = @p1"
	paramNoDate := "@p1 nvarchar(64)"
	respText := func(p []models.Payload) string {
		if len(p) == 0 || len(p[0].Message) == 0 {
			return ""
		}
		msg := p[0].Message[0]
		if msg.Type == binaryPayload {
			b, _ := base64.StdEncoding.DecodeString(msg.Data)
			return string(b)
		}
		return msg.Data
	}
	for _, isTDS := range []bool{false, true} {
		proto := "generic"
		if isTDS {
			proto = "mssql_tds"
		}
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(proto+"_"+state, func(t *testing.T) {
				const perPause = 1125 // 4 * 1125 = 4,500 recordings
				pool := make([]*models.Mock, 0, perPause*4)
				bgNames := make(map[string]bool, perPause*4)
				pauseStarts := []time.Duration{21 * time.Second, 41 * time.Second, 61 * time.Second, 81 * time.Second}
				var baseTDSReq []byte
				if isTDS {
					baseTDSReq = buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{pollUUID})
				}
				for pIdx, pStart := range pauseStarts {
					ans := "own-ans-A\n"
					if pIdx >= 2 {
						ans = "own-ans-B\n"
					}
					for i := 0; i < perPause; i++ {
						nm := fmt.Sprintf("poll4500-%s-p%d-%04d", proto, pIdx+1, i)
						ts := recTS.Add(pStart + time.Duration(i)*time.Microsecond)
						var m *models.Mock
						if isTDS {
							req := append([]byte(nil), baseTDSReq...)
							m = makeBinaryGenericMock(nm, req, []byte(ans), ts)
						} else {
							m = makePlainLineGenericMock(nm, fmt.Sprintf("READ own %s\n", pollUUID), ans, ts, false)
						}
						pool = append(pool, m)
						bgNames[nm] = true
					}
				}
				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, outside)
				db.now = recTS
				var livePoll []byte
				if isTDS {
					livePoll = append([]byte(nil), baseTDSReq...)
				} else {
					livePoll = []byte(fmt.Sprintf("READ own %s\n", pollUUID))
				}
				for call := 0; call < 5; call++ {
					ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{livePoll}, db)
					if err != nil || !ok {
						t.Fatalf("call %d: matched=%v err=%v, want own-ans-B", call+1, ok, err)
					}
					if got := respText(resp); got != "own-ans-B\n" {
						t.Fatalf("call %d: got %q, want %q", call+1, got, "own-ans-B\n")
					}
				}
			})
		}
	}
}

// TestTDSPollReads_OpenTest_ResetConnectionOnCall1And4_RepeatsLast reproduces
// the live MSSQL POLLU/POLLOLD open-test 1,2,3,1,1 regression where recording
// #1 had RESETCONNECTION=0x08 (landing in bgUnfSingle) while #2/#3 had 0x00,
// and live calls 1 and 4-5 carry RESETCONNECTION=0x08.
func TestTDSPollReads_OpenTest_ResetConnectionOnCall1And4_RepeatsLast(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	pollUUID := "550e8400-e29b-41d4-a716-446655440077"
	sqlNoDate := "SELECT val FROM own_tbl WHERE id = @p1"
	paramNoDate := "@p1 nvarchar(64)"
	pool := make([]*models.Mock, 0, 24)
	bgNames := make(map[string]bool, 24)
	for i := 0; i < 20; i++ {
		nm := fmt.Sprintf("tds-bg-rc-%02d", i)
		uid := fmt.Sprintf("00000000-0000-4000-a000-%012d", i+1)
		req := buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{uid})
		pool = append(pool, makeBinaryGenericMock(nm, req, []byte("other\n"), recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
		bgNames[nm] = true
	}
	wantAns := []string{"own-1\n", "own-2\n", "own-3\n"}
	for i, ans := range wantAns {
		nm := fmt.Sprintf("tds-poll-rc-%d", i+1)
		req := buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{pollUUID})
		if i == 0 {
			req[1] |= 0x08 // Recording #1 alone has RESETCONNECTION=0x08
		}
		pool = append(pool, makeBinaryGenericMock(nm, req, []byte(ans), recTS.Add(22*time.Second+time.Duration(i)*10*time.Millisecond)))
		bgNames[nm] = true
	}
	db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, false)
	db.now = recTS
	resetFlags := []byte{0x08, 0x00, 0x00, 0x08, 0x08}
	for call, flag := range resetFlags {
		live := buildTDSSpExecuteSQLListWriteRPC(sqlNoDate, paramNoDate, []string{pollUUID})
		live[1] |= flag
		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("call %d: matched=%v err=%v", call+1, ok, err)
		}
		raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		wantIdx := call
		if wantIdx >= len(wantAns) {
			wantIdx = len(wantAns) - 1
		}
		if string(raw) != wantAns[wantIdx] {
			t.Fatalf("call %d (flag=0x%02x): got %q, want %q", call+1, flag, string(raw), wantAns[wantIdx])
		}
	}
}

type baseOnlyScopeWrapper struct {
	integrations.MockMemDb
	base integrations.MockMemDb
}

func (w *baseOnlyScopeWrapper) BaseMockDb() integrations.MockMemDb { return w.base }

type scopedViewWrapper struct {
	integrations.MockMemDb
	base integrations.MockMemDb
	rev  uint64
}

func (w *scopedViewWrapper) BaseMockDb() integrations.MockMemDb     { return w.base }
func (w *scopedViewWrapper) RootMockMemDb() integrations.MockMemDb  { return w.base }
func (w *scopedViewWrapper) OutsidePoolRevision(models.Kind) uint64 { return w.rev }
func (w *scopedViewWrapper) Keep(slot any, makeVal func() any) (any, bool) {
	return integrations.Keep(w.base, slot, makeVal)
}

type heldScopeWrapper struct {
	integrations.MockMemDb
	inner integrations.MockMemDb
}

func (w *heldScopeWrapper) RootMockMemDb() integrations.MockMemDb { return w.inner }
func (w *heldScopeWrapper) Moved() string                         { return "" }

// TestTwoHeldScopesShareBaseCache AND
// two distinct per-call held wrappers on one base
// share caches, while unwrapGenericCacheView STOPS at a per-connection/worker
// view owning its own OutsidePoolRevision (scopedMockDb).
func TestTwoHeldScopesShareBaseCache(t *testing.T) {
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	m := makePlainLineGenericMock("held-m1", "READ own a\n", "own-a\n", recTS.Add(21*time.Second), false)
	base := newSharedWriteScanKeptMockDB(nil, []*models.Mock{m}, map[string]bool{m.Name: true}, sched, 1, true)
	scope1 := &baseOnlyScopeWrapper{MockMemDb: base, base: base}
	scope2 := &baseOnlyScopeWrapper{MockMemDb: base, base: base}

	if got := unwrapGenericRootDB(scope1); got != base {
		t.Fatalf("unwrapGenericRootDB(scope1) = %T, want base %T", got, base)
	}
	st1, _, _, _ := getGenericDynamicEcho(scope1)
	st2, _, _, _ := getGenericDynamicEcho(scope2)
	if st1 == nil || st2 == nil || st1 != st2 {
		t.Fatalf("two BaseMockDb wrappers on one base did not share genericDynamicEchoState: %p vs %p", st1, st2)
	}
	markOutsideServedOnDB(scope1, m)
	if !isOutsideServedOnDB(scope2, m) {
		t.Fatalf("outsideServedOnDB set on scope1 not visible on scope2")
	}
	p1, _, ok1 := integrations.CurrentPauseIndex(unwrapGenericRootDB(scope1))
	p2, _, ok2 := integrations.CurrentPauseIndex(unwrapGenericRootDB(scope2))
	if !ok1 || !ok2 || p1 != 1 || p2 != 1 {
		t.Fatalf("CurrentPauseIndex across wrappers = (%d,%v) vs (%d,%v), want (1,true)", p1, ok1, p2, ok2)
	}
	// unwrap ONLY *heldScope (RoundScope) and STOP at a
	// view owning its own OutsidePoolRevision (scopedMockDb).
	scoped1 := &scopedViewWrapper{MockMemDb: base, base: base, rev: integrations.ElsewhereGeneration + 1}
	heldOverScoped := &heldScopeWrapper{MockMemDb: scoped1, inner: scoped1}
	if got := unwrapGenericCacheView(scoped1); got != scoped1 {
		t.Fatalf("unwrapGenericCacheView stripped scoped view: got %T, want scoped1", got)
	}
	if got := unwrapGenericCacheView(heldOverScoped); got != scoped1 {
		t.Fatalf("unwrapGenericCacheView over heldScope(scoped1) = %T, want scoped1", got)
	}
	// B1: two scoped views with non-kept OutsidePoolRevision (even
	// when sharing the same revision value) sharing one MockManager via Keep()
	// must keep servedNames and pollBucket* state completely isolated.
	scoped2 := &scopedViewWrapper{MockMemDb: base, base: base, rev: integrations.ElsewhereGeneration + 1}
	mIso := makePlainLineGenericMock("iso-m", "READ own iso\n", "own-iso\n", recTS.Add(22*time.Second), false)
	markOutsideServedOnDB(scoped1, mIso)
	if !isOutsideServedOnDB(scoped1, mIso) {
		t.Fatalf("scoped1 did not see its own markOutsideServedOnDB")
	}
	if isOutsideServedOnDB(scoped2, mIso) {
		t.Fatalf("scoped1 markOutsideServedOnDB leaked into scoped2")
	}
	mClaim := makePlainLineGenericMock("claim-m", "READ own claim\n", "own-claim\n", recTS.Add(23*time.Second), false)
	if !tryClaimOutsideServedOnDB(scoped1, mClaim) {
		t.Fatalf("scoped1 failed first tryClaimOutsideServedOnDB")
	}
	if !tryClaimOutsideServedOnDB(scoped2, mClaim) {
		t.Fatalf("scoped1 tryClaimOutsideServedOnDB blocked scoped2")
	}
	echo1, ep1, _, _ := getGenericDynamicEcho(scoped1)
	var bSig [32]byte
	bSig[0] = 0x42
	echo1.setPollBucketLast(scoped1, ep1, bSig, mIso)
	echo1.setPollBucketDiff(scoped1, ep1, bSig, true)
	if got := echo1.getPollBucketLast(scoped1, ep1, bSig); got != mIso {
		t.Fatalf("scoped1 lost its own pollBucketLast: got %v", got)
	}
	if got := echo1.getPollBucketLast(scoped2, ep1, bSig); got != nil {
		t.Fatalf("scoped1 pollBucketLast leaked into scoped2: got %v", got)
	}
	if _, known := echo1.getPollBucketDiff(scoped2, ep1, bSig); known {
		t.Fatalf("scoped1 pollBucketDiff leaked into scoped2")
	}
}

// TestMarkedDateBesideStrictID_NewIDRefused_GenericAndMSSQL covers
// 21:57 #2 + 22:03 #1 + 21:35 #3: a mark on the DATE beside an unmarked ID
// frees ONLY the date (never hijacking new IDs with the marked row's answer).
// With > 256 rows of the shape and a day in the body:
// - Generic (3.13.23 refuses new UUIDs): brand-new UUIDs MUST be refused
// (same as without a mark), while the recorded ID with a moved date still
// answers.
// - SQL Server MS-TDS (13.23 answers new UUIDs 5/5 with or
// without a mark, NO new refusal): brand-new UUIDs MUST NOT be hijacked by
// the date-marked row (own-7528bb37) and instead get the exact same
// unmarked answer as without a mark.
func TestMarkedDateBesideStrictID_NewIDRefused_GenericAndMSSQL(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	windows := make([]models.TestWindow, 4)
	for i := 0; i < 4; i++ {
		st := recTS.Add(time.Duration(i*20+10) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}
	sched := models.NewWindowSchedule(windows)
	markedRowUID := "7528bb37-1111-4111-a111-000000000003"
	newUIDs := []string{
		"99990001-1111-4111-a111-000000000001",
		"99990002-1111-4111-a111-000000000002",
		"99990003-1111-4111-a111-000000000003",
		"99990004-1111-4111-a111-000000000004",
		"99990005-1111-4111-a111-000000000005",
	}

	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run("generic_"+state, func(t *testing.T) {
			pool := make([]*models.Mock, 0, 281)
			bgNames := make(map[string]bool, 281)
			for i := 0; i < 280; i++ {
				uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
				nm := fmt.Sprintf("gen-beside-%03d", i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				m := makePlainLineGenericMock(nm, fmt.Sprintf("READ own %s 2026-12-28\n", uid), fmt.Sprintf("own-fill-%03d\n", i), ts, false)
				pool = append(pool, m)
				bgNames[nm] = true
			}
			mMarked := makePlainLineGenericMock("gen-marked-date", fmt.Sprintf("READ own %s 2026-12-28\n", markedRowUID), "own-7528bb37\n", recTS.Add(62*time.Second), false)
			mMarked.Noise = []string{"^2026-12-28$"}
			pool = append(pool, mMarked)
			bgNames[mMarked.Name] = true
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, outside)
			db.now = liveNow
			db.setRecordedSet(pool)

			// 5 brand-new UUIDs beside marked date MUST all be refused.
			for _, uid := range newUIDs {
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-29\n", uid))}, db)
				if err != nil {
					t.Fatalf("generic %s new uid %s: err=%v", state, uid, err)
				}
				if ok {
					t.Fatalf("generic %s new uid %s: MUST refuse (date mark must not free unmarked ID), got %v", state, uid, resp)
				}
			}
			// Recorded ID with moved date (covered by date mark) MUST still answer.
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-29\n", markedRowUID))}, db)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "own-7528bb37\n" {
				t.Fatalf("generic %s recorded uid with marked date: ok=%v err=%v resp=%v, want own-7528bb37", state, ok, err, resp)
			}
		})

		t.Run("generic_binary_non_tds_"+state, func(t *testing.T) {
			pool := make([]*models.Mock, 0, 281)
			bgNames := make(map[string]bool, 281)
			for i := 0; i < 280; i++ {
				uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
				nm := fmt.Sprintf("genbin-beside-%03d", i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				m := makeBinaryGenericMock(nm, []byte(fmt.Sprintf("READ own %s 2026-12-28\n", uid)), []byte(fmt.Sprintf("own-fill-%03d\n", i)), ts)
				pool = append(pool, m)
				bgNames[nm] = true
			}
			recMarkedBytes := []byte(fmt.Sprintf("READ own %s 2026-12-28\n", markedRowUID))
			mMarked := makeBinaryGenericMock("genbin-marked-date", recMarkedBytes, []byte("own-7528bb37\n"), recTS.Add(62*time.Second))
			// Include both the literal date and a base64-matching pattern to
			// prove genericMarkedRowUnmarkedSlotsAllowed runs BEFORE
			// sentReq.isRecordedMasked (B2, ).
			mMarked.Noise = []string{"^2026-12-28$", "^" + base64.StdEncoding.EncodeToString(recMarkedBytes) + "$"}
			pool = append(pool, mMarked)
			bgNames[mMarked.Name] = true
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, outside)
			db.now = liveNow
			db.setRecordedSet(pool)

			for _, uid := range newUIDs {
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-29\n", uid))}, db)
				if err != nil {
					t.Fatalf("generic_binary %s new uid %s: err=%v", state, uid, err)
				}
				if ok {
					t.Fatalf("generic_binary %s new uid %s: MUST refuse (unmarked UUID must not be bypassed by binary isRecordedMasked), got %v", state, uid, resp)
				}
			}
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-29\n", markedRowUID))}, db)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("generic_binary %s recorded uid with marked date: ok=%v err=%v", state, ok, err)
			}
			raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
			if string(raw) != "own-7528bb37\n" {
				t.Fatalf("generic_binary %s recorded uid: got %q, want own-7528bb37", state, string(raw))
			}
		})

		t.Run("mssql_tds_"+state, func(t *testing.T) {
			sqlSel := "SELECT val FROM items WHERE id = @p1 AND day = @p2"
			paramDecl := "@p1 nvarchar(64),@p2 nvarchar(16)"
			pool := make([]*models.Mock, 0, 281)
			bgNames := make(map[string]bool, 281)
			for i := 0; i < 280; i++ {
				uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
				nm := fmt.Sprintf("tds-beside-%03d", i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				req := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{uid, "2026-12-28"})
				m := makeBinaryGenericMock(nm, req, []byte(fmt.Sprintf("own-fill-%03d\n", i)), ts)
				pool = append(pool, m)
				bgNames[nm] = true
			}
			mMarked := makeBinaryGenericMock(
				"tds-marked-date",
				buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{markedRowUID, "2026-12-28"}),
				[]byte("own-7528bb37\n"),
				recTS.Add(62*time.Second),
			)
			mMarked.Noise = []string{"^2026-12-28$"}
			pool = append(pool, mMarked)
			bgNames[mMarked.Name] = true
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, outside)
			db.now = liveNow
			db.setRecordedSet(pool)

			// SQL Server 3.13.23 answers new UUIDs 5/5 with or
			// without a mark (NO new refusal); the date mark must simply change
			// nothing and NEVER hijack new UUIDs with own-7528bb37.
			for _, uid := range newUIDs {
				liveReq := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{uid, "2026-12-29"})
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{liveReq}, db)
				if err != nil {
					t.Fatalf("mssql %s new uid %s: err=%v", state, uid, err)
				}
				if !ok || len(resp) == 0 {
					t.Fatalf("mssql %s new uid %s: forbids new refusal on SQL Server new UUID, got ok=%v", state, uid, ok)
				}
				raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
				if string(raw) == "own-7528bb37\n" {
					t.Fatalf("mssql %s new uid %s: date mark hijacked unmarked @p1 UUID with %q", state, uid, string(raw))
				}
			}
			// Recorded ID with moved date MUST still answer.
			liveSame := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{markedRowUID, "2026-12-29"})
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{liveSame}, db)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("mssql %s recorded uid with marked date: ok=%v err=%v", state, ok, err)
			}
			raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
			if string(raw) != "own-7528bb37\n" {
				t.Fatalf("mssql %s recorded uid with marked date: got %q, want own-7528bb37", state, string(raw))
			}
		})
	}
}

type perTestUnpooledExactDB struct {
	*sharedWriteScanKeptMockDB
	poolNames map[string]bool
}

func (db *perTestUnpooledExactDB) InPool(m *models.Mock) (bool, bool) {
	if m == nil {
		return false, true
	}
	return db.poolNames[m.Name], true
}

func (db *perTestUnpooledExactDB) InRecordedTestWindow(ts time.Time) (bool, bool) {
	if db.sched == nil || ts.IsZero() {
		return false, false
	}
	_, _, owned := db.sched.OwnerOf(ts, models.MockWindowEdgeSkew)
	return owned, true
}

// TestExactRecordedCallsAllPauses_PerTestAndUnpooled_GenericAndMSSQL covers
// (verifies both
// live --debug runs):
// 1. 3.13.23 stamps metadata.lifetime=perTest on every non-handshake exchange
// even strictly between tests (outside_rule_a.go:255);
// 2. 3.13.23's 500ms pre-test mappings.yaml puts app-own pause 4..9 mocks
// outside poolNames (InPool==false) even though their timestamps lie
// strictly outside every recorded test window (match.go:4321).
//
// With > 256 rows of the shape + day in body, verifies ALL 9 pauses (reads AND
// writes, including MSSQL RESETCONNECTION 0x09 vs fresh-conn 0x01) answer
// 100% accurately in BOTH Generic and SQL Server, in BOTH gap and open states,
// while a recording strictly INSIDE another test window stays refused.
func TestExactRecordedCallsAllPauses_PerTestAndUnpooled_GenericAndMSSQL(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	windows := make([]models.TestWindow, 9)
	for i := 0; i < 9; i++ {
		st := recTS.Add(time.Duration(i*20+10) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}
	sched := models.NewWindowSchedule(windows)

	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run("generic_perTest_unpooled_"+state, func(t *testing.T) {
			resident := make([]*models.Mock, 0, 290)
			allRec := make([]*models.Mock, 0, 310)
			bgNames := make(map[string]bool, 310)
			poolNames := make(map[string]bool, 310)
			for i := 0; i < 270; i++ {
				uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
				nm := fmt.Sprintf("fill-r-%03d", i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				m := makePlainLineGenericMock(nm, fmt.Sprintf("READ own %s 2026-12-28\n", uid), fmt.Sprintf("own-fill-%03d\n", i), ts, false)
				m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				resident = append(resident, m)
				allRec = append(allRec, m)
				bgNames[nm] = true
				poolNames[nm] = true
			}
			for p := 1; p <= 9; p++ {
				rUID := fmt.Sprintf("15000000-0000-4000-a000-%012d", p)
				wUID := fmt.Sprintf("16000000-0000-4000-a000-%012d", p)
				tsR := recTS.Add(time.Duration(p*20)*time.Second + 150*time.Millisecond)
				tsW := recTS.Add(time.Duration(p*20)*time.Second + 160*time.Millisecond)
				mr := makePlainLineGenericMock(fmt.Sprintf("app-r-p%d", p), fmt.Sprintf("READ own %s 2026-12-28\n", rUID), fmt.Sprintf("own-p%d\n", p), tsR, false)
				mw := makePlainLineGenericMock(fmt.Sprintf("app-w-p%d", p), fmt.Sprintf("WRITE log %s 2026-12-28\n", wUID), fmt.Sprintf("wrote-p%d\n", p), tsW, false)
				// Simulate 3.13.23: metadata.lifetime=perTest on EVERY exchange,
				// AND pauses 4..9 evicted from resident RAM + absent from poolNames.
				mr.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				mw.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				allRec = append(allRec, mr, mw)
				if p <= 3 {
					resident = append(resident, mr, mw)
					bgNames[mr.Name] = true
					bgNames[mw.Name] = true
					poolNames[mr.Name] = true
					poolNames[mw.Name] = true
				}
			}
			// Inside-test-5 recording MUST remain refused (never leaked by pause 4..9 fix).
			otherUID := "99999999-0000-4000-a000-000000000005"
			mInside := makePlainLineGenericMock("inside-test-5", fmt.Sprintf("READ own %s 2026-12-28\n", otherUID), "secret-t5\n", recTS.Add(95*time.Second), true)
			allRec = append(allRec, mInside)

			base := newSharedWriteScanKeptMockDB(nil, resident, bgNames, sched, 3, outside)
			base.now = recTS
			base.setRecordedSet(allRec)
			db := &perTestUnpooledExactDB{sharedWriteScanKeptMockDB: base, poolNames: poolNames}

			for p := 1; p <= 9; p++ {
				rUID := fmt.Sprintf("15000000-0000-4000-a000-%012d", p)
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-28\n", rUID))}, db)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != fmt.Sprintf("own-p%d\n", p) {
					t.Fatalf("generic %s read pause %d: ok=%v err=%v resp=%v, want own-p%d", state, p, ok, err, resp, p)
				}
				wUID := fmt.Sprintf("16000000-0000-4000-a000-%012d", p)
				ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("WRITE log %s 2026-12-28\n", wUID))}, db)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != fmt.Sprintf("wrote-p%d\n", p) {
					t.Fatalf("generic %s write pause %d: ok=%v err=%v resp=%v, want wrote-p%d", state, p, ok, err, resp, p)
				}
			}
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte(fmt.Sprintf("READ own %s 2026-12-28\n", otherUID))}, db)
			if err != nil || ok {
				t.Fatalf("generic %s inside-test-5 read MUST refuse, got ok=%v err=%v resp=%v", state, ok, err, resp)
			}
		})

		t.Run("mssql_tds_perTest_unpooled_"+state, func(t *testing.T) {
			sqlSel := "SELECT val FROM items WHERE id = @p1 AND day = @p2"
			sqlIns := "INSERT INTO items (id, day) VALUES (@p1, @p2)"
			paramDecl := "@p1 nvarchar(64),@p2 nvarchar(16)"
			resident := make([]*models.Mock, 0, 290)
			allRec := make([]*models.Mock, 0, 310)
			bgNames := make(map[string]bool, 310)
			poolNames := make(map[string]bool, 310)
			for i := 0; i < 270; i++ {
				uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
				nm := fmt.Sprintf("tds-fill-r-%03d", i)
				ts := recTS.Add(time.Duration(((i%3)+1)*20+1)*time.Second + time.Duration(i)*time.Millisecond)
				req := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{uid, "2026-12-28"})
				req[1] |= 0x08 // pooled conn RESETCONNECTION=0x09
				m := makeBinaryGenericMock(nm, req, []byte(fmt.Sprintf("own-fill-%03d\n", i)), ts)
				m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				resident = append(resident, m)
				allRec = append(allRec, m)
				bgNames[nm] = true
				poolNames[nm] = true
			}
			for p := 1; p <= 9; p++ {
				rUID := fmt.Sprintf("15000000-0000-4000-a000-%012d", p)
				wUID := fmt.Sprintf("16000000-0000-4000-a000-%012d", p)
				tsR := recTS.Add(time.Duration(p*20)*time.Second + 150*time.Millisecond)
				tsW := recTS.Add(time.Duration(p*20)*time.Second + 160*time.Millisecond)
				rReq := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{rUID, "2026-12-28"})
				rReq[1] |= 0x08
				wReq := buildTDSSpExecuteSQLListWriteRPC(sqlIns, paramDecl, []string{wUID, "2026-12-28"})
				wReq[1] |= 0x08
				mr := makeBinaryGenericMock(fmt.Sprintf("tds-app-r-p%d", p), rReq, []byte(fmt.Sprintf("own-p%d\n", p)), tsR)
				mw := makeBinaryGenericMock(fmt.Sprintf("tds-app-w-p%d", p), wReq, []byte(fmt.Sprintf("wrote-p%d\n", p)), tsW)
				mr.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				mw.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				allRec = append(allRec, mr, mw)
				if p <= 3 {
					resident = append(resident, mr, mw)
					bgNames[mr.Name] = true
					bgNames[mw.Name] = true
					poolNames[mr.Name] = true
					poolNames[mw.Name] = true
				}
			}
			base := newSharedWriteScanKeptMockDB(nil, resident, bgNames, sched, 3, outside)
			base.now = recTS
			base.setRecordedSet(allRec)
			db := &perTestUnpooledExactDB{sharedWriteScanKeptMockDB: base, poolNames: poolNames}

			for p := 1; p <= 9; p++ {
				rUID := fmt.Sprintf("15000000-0000-4000-a000-%012d", p)
				wUID := fmt.Sprintf("16000000-0000-4000-a000-%012d", p)
				rLive := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{rUID, "2026-12-28"})
				wLive := buildTDSSpExecuteSQLListWriteRPC(sqlIns, paramDecl, []string{wUID, "2026-12-28"})
				// Pauses 1..4 on reused conn (0x09), pauses 5..9 on fresh conn (0x01).
				if p <= 4 {
					rLive[1] |= 0x08
					wLive[1] |= 0x08
				}
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{rLive}, db)
				if err != nil || !ok || len(resp) == 0 {
					t.Fatalf("mssql %s read pause %d: ok=%v err=%v", state, p, ok, err)
				}
				rawR, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
				if string(rawR) != fmt.Sprintf("own-p%d\n", p) {
					t.Fatalf("mssql %s read pause %d: got %q, want own-p%d", state, p, string(rawR), p)
				}
				ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{wLive}, db)
				if err != nil || !ok || len(resp) == 0 {
					t.Fatalf("mssql %s write pause %d: ok=%v err=%v", state, p, ok, err)
				}
				rawW, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
				if string(rawW) != fmt.Sprintf("wrote-p%d\n", p) {
					t.Fatalf("mssql %s write pause %d: got %q, want wrote-p%d", state, p, string(rawW), p)
				}
			}
		})
	}
}

type spentBgPollDB struct {
	*sharedWriteScanKeptMockDB
	spent []*models.Mock
}

func (d *spentBgPollDB) MarkMockAsUsed(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.usedNames[m.Name] {
		d.usedNames[m.Name] = true
		for i, existing := range d.unfiltered {
			if existing != nil && existing.Name == m.Name {
				d.spent = append(d.spent, existing)
				d.unfiltered = append(d.unfiltered[:i], d.unfiltered[i+1:]...)
				d.stageGen++
				break
			}
		}
	}
	return true
}

func (d *spentBgPollDB) Background(kind models.Kind) []*models.Mock {
	if kind != models.GENERIC {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, len(d.unfiltered))
	copy(out, d.unfiltered)
	return out
}

func (d *spentBgPollDB) SpentBackground(kind models.Kind) []*models.Mock {
	if kind != models.GENERIC {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, len(d.spent))
	copy(out, d.spent)
	return out
}

// TestTDSPoll40_OpenTest_Call5RepeatsPresentPause
// when pause 3 holds 4 LifetimePerTest poll recordings (own-B) and pause 1
// holds 36 recordings (own-A), calls 1..4 in an open test consume pause 3 into
// SpentBackground; call 5 MUST repeat pause 3 (own-B) instead of falling back
// to pause 1 (own-A).
func TestTDSPoll40_OpenTest_Call5RepeatsPresentPause(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	windows := make([]models.TestWindow, 4)
	for i := 0; i < 4; i++ {
		st := recTS.Add(time.Duration(i*20+10) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}
	sched := models.NewWindowSchedule(windows)
	sqlSel := "SELECT value FROM own WHERE id = @p1"
	paramDecl := "@p1 nvarchar(36)"
	pollUUID := "30000001-0000-4000-a000-000000000001"

	pool := make([]*models.Mock, 0, 40)
	bgNames := make(map[string]bool, 40)
	for i := 0; i < 36; i++ {
		req := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{pollUUID})
		req[1] |= 0x08
		nm := fmt.Sprintf("tds-poll40-p1-%02d", i)
		m := makeBinaryGenericMock(nm, req, []byte("own-ced3789a\n"), recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond))
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		pool = append(pool, m)
		bgNames[nm] = true
	}
	for i := 0; i < 4; i++ {
		req := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{pollUUID})
		req[1] |= 0x08
		nm := fmt.Sprintf("tds-poll40-p3-%02d", i)
		m := makeBinaryGenericMock(nm, req, []byte("own-8e725969\n"), recTS.Add(61*time.Second+time.Duration(i)*time.Millisecond))
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		pool = append(pool, m)
		bgNames[nm] = true
	}
	base := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, false)
	base.now = recTS
	db := &spentBgPollDB{sharedWriteScanKeptMockDB: base}

	for call := 1; call <= 5; call++ {
		live := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{pollUUID})
		if call == 1 || call == 4 {
			live[1] |= 0x08
		}
		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("call %d: ok=%v err=%v", call, ok, err)
		}
		raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		if string(raw) != "own-8e725969\n" {
			t.Fatalf("call %d: got %q, want own-8e725969 (must repeat pause 3 from SpentBackground, never fall back to pause 1)", call, string(raw))
		}
	}
}

// windowUsedReorderPollDB mirrors MockManager's open-test OutsideCallRead
// consumption (exact.go:3355-3465, 3559-3562, 10545 + mockmanager.go:2115):
// MarkMockAsUsed moves the consumed read into the descending-timestamp
// usedNonWrites tail (preserving len, first, and the earliest startup mock at
// last) and increments StagingGeneration (m.staged) WITHOUT bumping
// OutsidePoolRevision.
type windowUsedReorderPollDB struct {
	*sharedWriteScanKeptMockDB
	usedTail []*models.Mock
}

func (d *windowUsedReorderPollDB) MarkMockAsUsed(m models.Mock) bool {
	if m.Name == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.usedNames == nil {
		d.usedNames = make(map[string]bool)
	}
	if d.usedNames[m.Name] {
		return true
	}
	d.usedNames[m.Name] = true
	for i, existing := range d.unfiltered {
		if existing != nil && existing.Name == m.Name {
			d.unfiltered = append(d.unfiltered[:i], d.unfiltered[i+1:]...)
			d.usedTail = append(d.usedTail, existing)
			// Sort usedTail descending by ReqTimestampMock (exact.go:3448-3465)
			// so the earliest startup read stays at the very end (cands[n-1]).
			for j := len(d.usedTail) - 1; j > 0; j-- {
				if d.usedTail[j].Spec.ReqTimestampMock.After(d.usedTail[j-1].Spec.ReqTimestampMock) {
					d.usedTail[j], d.usedTail[j-1] = d.usedTail[j-1], d.usedTail[j]
				}
			}
			// bumpWindowOrder: bumps StagingGeneration, NOT OutsidePoolRevision.
			d.stageGen++
			break
		}
	}
	return true
}

func (d *windowUsedReorderPollDB) GetSessionMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.filtered)+len(d.unfiltered)+len(d.usedTail))
	out = append(out, d.filtered...)
	out = append(out, d.unfiltered...)
	out = append(out, d.usedTail...)
	return out, nil
}

// TestTDSPoll40_OpenTest_WindowUsedReorderInvalidatesSharedBgFastIndex
// reproduces the exact huntg4 live failure: when open-test
// OutsideCallRead consumption reorders bgUnf via windowUsed (bumping
// StagingGeneration while leaving OutsidePoolRevision, len, first, mid, and
// last unchanged), getOrBuildSharedBgFastIndex MUST NOT reuse stale []int
// indices against the shifted slice (which caused call 4 of 10 unused pause-3
// polls to miss pause 3 and serve pause 1's own-ced3789a).
func TestTDSPoll40_OpenTest_WindowUsedReorderInvalidatesSharedBgFastIndex(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 2, 22, 40, 0, time.UTC)
	windows := make([]models.TestWindow, 5)
	for i := 0; i < 5; i++ {
		st := recTS.Add(time.Duration(i*20+10) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("get-t-by-id-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}
	sched := models.NewWindowSchedule(windows)
	sqlSel := "SELECT value FROM own WHERE id = @p1"
	paramDecl := "@p1 nvarchar(36)"
	pollUUID := "ced3789a-a51f-4fb8-a3c9-5fe1e901eac3"

	const total = 1600
	p1Slots := []int{11, 14, 17, 20, 23, 26, 29, 32, 35, 38}
	p2Slots := []int{418, 421, 424, 427, 430, 433, 436, 439, 442, 445}
	// Exact huntg4 pause-3 slot offsets (all > total/2=800, with a +2 gap at 847->849).
	p3Slots := []int{825, 828, 831, 834, 837, 840, 843, 847, 849, 853}
	p4Slots := []int{1232, 1235, 1238, 1241, 1244, 1247, 1250, 1253, 1256, 1259}

	slotPoll := make(map[int]struct {
		pause int
		idx   int
	}, 40)
	for i, s := range p1Slots {
		slotPoll[s] = struct{ pause, idx int }{1, i}
	}
	for i, s := range p2Slots {
		slotPoll[s] = struct{ pause, idx int }{2, i}
	}
	for i, s := range p3Slots {
		slotPoll[s] = struct{ pause, idx int }{3, i}
	}
	for i, s := range p4Slots {
		slotPoll[s] = struct{ pause, idx int }{4, i}
	}

	pool := make([]*models.Mock, 0, total)
	bgNames := make(map[string]bool, total+1)
	for i := 0; i < total; i++ {
		if sp, ok := slotPoll[i]; ok {
			req := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{pollUUID})
			req[1] |= 0x08
			ans := []byte("own-ced3789a\n")
			if sp.pause >= 3 {
				ans = []byte("own-b601f651\n")
			}
			ts := recTS.Add(time.Duration(sp.pause*20+1)*time.Second + time.Duration(sp.idx*4)*time.Millisecond)
			nm := fmt.Sprintf("mock-p%d-%02d", sp.pause, sp.idx)
			m := makeBinaryGenericMock(nm, req, ans, ts)
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			pool = append(pool, m)
			bgNames[nm] = true
			continue
		}
		uid := fmt.Sprintf("10000000-0000-4000-a000-%012d", i+1)
		req := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{uid})
		req[1] |= 0x08
		nm := fmt.Sprintf("mock-fill-%04d", i)
		ts := recTS.Add(time.Duration(1+i/400)*20*time.Second + time.Duration(i%400)*time.Millisecond)
		m := makeBinaryGenericMock(nm, req, []byte("own-fill\n"), ts)
		pool = append(pool, m)
		bgNames[nm] = true
	}
	// Earlier startup read already in usedNonWrites so it remains at cands[n-1].
	startupReq := buildTDSSpExecuteSQLListWriteRPC("SELECT 1", "", nil)
	startupMock := makeBinaryGenericMock("mock-startup-0", startupReq, []byte("ok\n"), recTS.Add(1*time.Millisecond))
	bgNames[startupMock.Name] = true

	base := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 3, false)
	base.now = recTS
	db := &windowUsedReorderPollDB{
		sharedWriteScanKeptMockDB: base,
		usedTail:                  []*models.Mock{startupMock},
	}

	for call := 1; call <= 12; call++ {
		live := buildTDSSpExecuteSQLListWriteRPC(sqlSel, paramDecl, []string{pollUUID})
		live[1] |= 0x08
		ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("call %d: ok=%v err=%v", call, ok, err)
		}
		raw, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		if string(raw) != "own-b601f651\n" {
			t.Fatalf("call %d: got %q, want own-b601f651 (stale sharedBgFastIndex indices after windowUsed reorder)", call, string(raw))
		}
	}
}

// TestGeneric_ListDroppedIDsAndMarkedReadLoginKey
//
//	(a) 300 data-bearing writes of one shape where IDs exist ONLY inside a
//	 2-item JSON list: recorded ID #150 (flipped list order) MUST serve
//	 recording #150 (never #0's foreign answer), and a brand-new ID MUST
//	 NOT borrow #0's echoed foreign answer (gap & open).
//	(b) > 256 marked read recordings with two logins (loginA vs loginB) sending
//	 identical liveRaw concurrently MUST NOT coalesce across LoginHash, and
//	 two different bodies at the same moment MUST NOT share one answer.
func TestGeneric_ListDroppedIDsAndMarkedReadLoginKey(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	baseOpts := dynamicval.Options{
		RecordedAt: recTS.Add(21 * time.Second),
		Now:        liveNow,
		AppZone:    time.UTC,
	}
	mkUUID := func(prefix string, seq int) string {
		node := (uint64(seq)*0x9e3779b1 + 0x123456789abc) & 0xffffffffffff
		return fmt.Sprintf("%s-%04x-4%03x-9%03x-%012x",
			prefix, (seq*37+0x1a2b)&0xffff, (seq*13+0x3c4)&0xfff, (seq*29+0x5e6)&0xfff, node)
	}

	t.Run("a_list_only_ids_data_bearing_300", func(t *testing.T) {
		mkReq := func(seq int, flipped bool) []byte {
			a := fmt.Sprintf(`{"id":%q,"name":"alpha"}`, mkUUID("c94f82e1", seq*2+1))
			b := fmt.Sprintf(`{"id":%q,"name":"beta"}`, mkUUID("7d2e61b4", seq*2+2))
			items := a + "," + b
			if flipped {
				items = b + "," + a
			}
			return []byte(fmt.Sprintf(`WRITE orders {"op":"place","items":[%s]}`+"\n", items))
		}
		for _, outside := range []bool{true, false} {
			state := "open"
			if outside {
				state = "gap"
			}
			t.Run(state, func(t *testing.T) {
				pool := make([]*models.Mock, 0, 300)
				bgNames := make(map[string]bool, 300)
				for i := 0; i < 300; i++ {
					nm := fmt.Sprintf("a10-list-%04d", i)
					ans := fmt.Sprintf("wrote-%s\n", mkUUID("c94f82e1", i*2+1))
					m := makePlainLineGenericMock(nm, string(mkReq(i, false)), ans, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false)
					pool = append(pool, m)
					bgNames[nm] = true
				}
				db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
				db.now = liveNow
				claimFn := func(cand *models.Mock) bool {
					db.mu.Lock()
					defer db.mu.Unlock()
					if db.usedNames[cand.Name] {
						return false
					}
					db.usedNames[cand.Name] = true
					return true
				}

				// 1. Recorded ID #150 with flipped list order (misses literal
				// exact, enters ShapeBucketIndex): MUST serve a10-list-0150,
				// NEVER a10-list-0000's foreign answer.
				live150 := mkReq(150, true)
				wCtx150, _ := withGenericShapeBucketStoreClaim(ctx, claimFn)
				m150, _, ref150, _, _, _, _ := matchOutsideChangedWritePool(
					wCtx150, zap.NewNop(), db, [][]byte{live150}, pool, !outside, "direct", "a10-150-"+state, nil, nil, baseOpts,
				)
				if ref150 || m150 == nil || m150.Name != "a10-list-0150" {
					t.Fatalf("%s recorded #150 flipped: got m=%v ref=%v, want a10-list-0150", state, m150, ref150)
				}

				// 2. Brand-new IDs inside the 2-item list: MUST refuse in open
				// test (and in gap when answers echo the recorded UUID).
				liveNew := mkReq(9999, false)
				wCtxNew, _ := withGenericShapeBucketStoreClaim(ctx, claimFn)
				mNew, _, refNew, _, _, _, _ := matchOutsideChangedWritePool(
					wCtxNew, zap.NewNop(), db, [][]byte{liveNew}, pool, !outside, "direct", "a10-new-"+state, nil, nil, baseOpts,
				)
				if !refNew || mNew != nil {
					t.Fatalf("%s new list ID: got m=%v ref=%v, want refused", state, mNew, refNew)
				}
			})
		}
	})

	t.Run("b_marked_read_batched_exact_key_includes_login_and_body", func(t *testing.T) {
		rawA := []byte("READ acct {\"op\":\"bal\",\"day\":\"2026-12-28\",\"seq\":\"s9001\"}\n")
		rawB := []byte("READ acct {\"op\":\"bal\",\"day\":\"2026-12-28\",\"seq\":\"s9002\"}\n")
		loginA := GenericShapeBucketLoginHash(map[string]string{"tenant": "tenantA"})
		loginB := GenericShapeBucketLoginHash(map[string]string{"tenant": "tenantB"})
		qGap := integrations.ShapeBucketQueryOpts{Now: liveNow, AppZone: time.UTC, CurPause: 1, HasCurPause: true, PresentPauseOnly: true}
		qPause2 := integrations.ShapeBucketQueryOpts{Now: liveNow, AppZone: time.UTC, CurPause: 2, HasCurPause: true, PresentPauseOnly: true}

		kA := genericMarkedReadBatchExactKey(rawA, loginA, qGap)
		kB := genericMarkedReadBatchExactKey(rawA, loginB, qGap)
		kP2 := genericMarkedReadBatchExactKey(rawA, loginA, qPause2)
		kBodyB := genericMarkedReadBatchExactKey(rawB, loginA, qGap)
		if kA == kB {
			t.Fatalf("b: marked read batched exactKey collided across differing LoginHash")
		}
		if kA == kP2 {
			t.Fatalf("b: marked read batched exactKey collided across differing CurPause")
		}
		if kA == kBodyB {
			t.Fatalf("b: marked read batched exactKey collided across differing body")
		}

		// Also verify F2/F3: 4 marked bare-receipt writes called K+1 times
		// reuse the last fitting marked row after all unused are spent (and
		// never jump ahead of an unused unmarked row in another pause).
		poolF := make([]*models.Mock, 0, 270)
		bgF := make(map[string]bool, 270)
		for i := 0; i < 260; i++ {
			nm := fmt.Sprintf("f3-unm-%04d", i)
			req := fmt.Sprintf("WRITE hb {\"cust\":\"other\",\"id\":%q,\"day\":\"2026-12-27\"}\n", mkUUID("aa110000", i+1))
			poolF = append(poolF, makePlainLineGenericMock(nm, req, "OK\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
			bgF[nm] = true
		}
		for j := 0; j < 4; j++ {
			nm := fmt.Sprintf("f3-mk-%02d", j)
			req := fmt.Sprintf("WRITE hb {\"cust\":\"markc\",\"id\":%q,\"day\":\"2026-12-27\"}\n", mkUUID("bb220000", j+1))
			m := makePlainLineGenericMock(nm, req, "OK\n", recTS.Add(22*time.Second+time.Duration(j)*time.Millisecond), false)
			m.Noise = []string{`markc`}
			poolF = append(poolF, m)
			bgF[nm] = true
		}
		dbF := newSharedWriteScanKeptMockDB(nil, poolF, bgF, sched, 1, true)
		dbF.now = liveNow
		claimF := func(cand *models.Mock) bool {
			dbF.mu.Lock()
			defer dbF.mu.Unlock()
			if dbF.usedNames[cand.Name] {
				return false
			}
			dbF.usedNames[cand.Name] = true
			return true
		}
		for call := 0; call < 5; call++ {
			live := []byte(fmt.Sprintf("WRITE hb {\"cust\":\"livec\",\"id\":%q,\"day\":\"2026-12-28\"}\n", mkUUID("cc330000", call+1)))
			wCtx, _ := withGenericShapeBucketStoreClaim(ctx, claimF)
			m, _, ref, _, _, _, _ := matchOutsideChangedWritePool(wCtx, zap.NewNop(), dbF, [][]byte{live}, poolF, false, "direct", "f3-reuse", nil, nil, baseOpts)
			want := fmt.Sprintf("f3-mk-%02d", min(call, 3))
			if ref || m == nil || m.Name != want {
				t.Fatalf("F3 marked reuse call %d: got m=%v ref=%v, want %s", call+1, m, ref, want)
			}
		}
	})
}

// TestGeneric_PlainSearchWeekdayRecordedOnAnotherDay
// - "friday" recorded on Monday (2026-12-28) with date=2026-12-28 and
// replayed on Tuesday (2026-12-29) with date=2026-12-29 is an ordinary
// search value (equal to the recording, only the date moved) and MUST be
// served in BOTH gap (300-row giant bucket) and open test (5 own rows x 80
// calls + 200 concurrent callers), for Generic JSON and SQL Server TDS.
// - Twin: "monday" recorded on Monday (fitted its date!) and replayed as
// "friday" on Tuesday MUST still be refused.
func TestGeneric_PlainSearchWeekdayRecordedOnAnotherDay(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	// 2026-12-28 is Monday; 2026-12-29 is Tuesday.
	recMon := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveTue := recMon.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recMon.Add(10 * time.Second), End: recMon.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recMon.Add(30 * time.Second), End: recMon.Add(40 * time.Second)},
	})
	sqlStmt := "SELECT val FROM sched_tbl WHERE day_of_week = @p1 AND day = @p2 AND rid = @p3"
	paramDecl := "@p1 nvarchar(16),@p2 nvarchar(32),@p3 nvarchar(64)"
	mkUUID := func(pfx string, seq int) string {
		node := (uint64(seq)*0x9e3779b1 + 0x123456789abc) & 0xffffffffffff
		return fmt.Sprintf("%s-%04x-4%03x-9%03x-%012x",
			pfx, (seq*37+0x1a2b)&0xffff, (seq*13+0x3c4)&0xfff, (seq*29+0x5e6)&0xfff, node)
	}

	t.Run("tds_giant_300_plain_friday_served_and_twin_refused", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 300)
		bgNames := make(map[string]bool, 300)
		for i := 0; i < 300; i++ {
			nm := fmt.Sprintf("a11-tds-fri-%04d", i)
			req := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"friday", "2026-12-28", mkUUID("a1100001", i+1)})
			resp := buildSharedScanTDSTabularData("ok-friday")
			pool = append(pool, makeBinaryGenericMock(nm, req, resp, recMon.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
			bgNames[nm] = true
		}
		for _, outside := range []bool{true, false} {
			st := "open"
			if outside {
				st = "gap"
			}
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
			db.now = liveTue
			// 20 callers with new UUIDs, day_of_week="friday", day="2026-12-29" (Tuesday):
			// MUST ALL be served (friday did not fit Monday in the recording).
			for c := 0; c < 20; c++ {
				live := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"friday", "2026-12-29", mkUUID("b2200002", c+1)})
				ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{live}, db)
				if err != nil || !ok || len(resp) == 0 {
					t.Fatalf("tds %s caller %d (plain friday on Tuesday): ok=%v err=%v, want served", st, c+1, ok, err)
				}
			}
		}

		// Twin: "monday" recorded on Monday (fitted its date!), live sends
		// "friday" on Tuesday -> MUST be refused.
		twinPool := make([]*models.Mock, 0, 300)
		twinBG := make(map[string]bool, 300)
		for i := 0; i < 300; i++ {
			nm := fmt.Sprintf("a11-tds-mon-%04d", i)
			req := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"monday", "2026-12-28", mkUUID("c3300003", i+1)})
			resp := buildSharedScanTDSTabularData("ok-monday")
			twinPool = append(twinPool, makeBinaryGenericMock(nm, req, resp, recMon.Add(21*time.Second+time.Duration(i)*time.Millisecond)))
			twinBG[nm] = true
		}
		dbTwin := newSharedWriteScanKeptMockDB(nil, twinPool, twinBG, sched, 1, true)
		dbTwin.now = liveTue
		liveMisfit := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{"friday", "2026-12-29", mkUUID("d4400004", 1)})
		if ok, _, _ := fuzzyMatch(ctx, logger, [][]byte{liveMisfit}, dbTwin); ok {
			t.Fatalf("tds twin (monday fitted Monday, live friday on Tuesday): expected refused, got served")
		}
	})

	t.Run("generic_open_5_own_rows_80_calls_and_gap_300_plain_friday", func(t *testing.T) {
		own := make([]*models.Mock, 0, 5)
		for i := 0; i < 5; i++ {
			nm := fmt.Sprintf("a11-own-fri-%d", i)
			req := "READ sched {\"day_of_week\":\"friday\",\"day\":\"2026-12-28\",\"id\":\"k1\"}\n"
			own = append(own, makePlainLineGenericMock(nm, req, "own-friday-ok\n", recMon.Add(31*time.Second+time.Duration(i)*time.Millisecond), true))
		}
		dbOpen := newSharedWriteScanKeptMockDB(own, nil, map[string]bool{}, sched, 1, false)
		dbOpen.now = liveTue
		liveOpen := []byte("READ sched {\"day_of_week\":\"friday\",\"day\":\"2026-12-29\",\"id\":\"k1\"}\n")
		for call := 1; call <= 80; call++ {
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{liveOpen}, dbOpen)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "own-friday-ok\n" {
				t.Fatalf("open own call %d/80 (plain friday on Tuesday): ok=%v resp=%v err=%v", call, ok, resp, err)
			}
		}

		// Gap 300-row giant bucket with plain "friday" recorded on Monday.
		gapPool := make([]*models.Mock, 0, 300)
		gapBG := make(map[string]bool, 300)
		for i := 0; i < 300; i++ {
			nm := fmt.Sprintf("a11-gap-fri-%04d", i)
			req := "READ sched {\"day_of_week\":\"friday\",\"day\":\"2026-12-28\",\"id\":\"k1\"}\n"
			gapPool = append(gapPool, makePlainLineGenericMock(nm, req, "gap-friday-ok\n", recMon.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
			gapBG[nm] = true
		}
		dbGap := newSharedWriteScanKeptMockDB(nil, gapPool, gapBG, sched, 1, true)
		dbGap.now = liveTue
		for call := 1; call <= 20; call++ {
			ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{liveOpen}, dbGap)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "gap-friday-ok\n" {
				t.Fatalf("gap giant call %d/20 (plain friday on Tuesday): ok=%v resp=%v err=%v", call, ok, resp, err)
			}
		}
	})
}

// TestGenericAndTDS_UTF16LEEcho_DistinctServerReceipts_And_200Callers1Build covers
// Verifies UTF-16LE TDS UUID echo and distinct server-minted receipts
// {"reservation_id":"res-N"} with and without a date), and
// (200 equal callers on *heldScope/live store -> 1 build beside 2 WorkerViews -> 2 builds).
func TestGenericAndTDS_UTF16LEEcho_DistinctServerReceipts_And_200Callers1Build(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recTS.Add(30 * time.Second), End: recTS.Add(40 * time.Second)},
	})
	baseOpts := dynamicval.Options{
		RecordedAt: recTS.Add(21 * time.Second),
		Now:        liveNow,
		AppZone:    time.UTC,
	}
	mkUUID := func(pfx string, seq int) string {
		node := (uint64(seq)*0x9e3779b1 + 0x123456789abc) & 0xffffffffffff
		return fmt.Sprintf("%s-%04x-4%03x-9%03x-%012x",
			pfx, (seq*37+0x1a2b)&0xffff, (seq*13+0x3c4)&0xfff, (seq*29+0x5e6)&0xfff, node)
	}
	encUTF16LE := func(s string) []byte {
		out := make([]byte, len(s)*2)
		for i := 0; i < len(s); i++ {
			out[2*i] = s[i]
		}
		return out
	}

	// B1: SQL Server UTF-16LE NVARCHAR request & response echoing recorded UUID.
	t.Run("b1_tds_utf16le_foreign_uuid_refused", func(t *testing.T) {
		sqlStmt := "INSERT INTO res_tbl(payload) OUTPUT INSERTED.echo_id VALUES (@p1)"
		paramDecl := "@p1 nvarchar(4000)"
		recUUID := mkUUID("a10b1001", 1)
		liveUUID := mkUUID("b20b2002", 99)
		recReq := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{fmt.Sprintf(`{"id":%q}`, recUUID)})
		liveReq := buildTDSSpExecuteSQLListWriteRPC(sqlStmt, paramDecl, []string{fmt.Sprintf(`{"id":%q}`, liveUUID)})
		// UTF-16LE TDS response echoing recUUID (not ASCII).
		utf16Resp := append([]byte{0x04, 0x01, 0x00, 0x50, 0x00, 0x33, 0x01, 0x00}, encUTF16LE("wrote-"+recUUID)...)
		cand := makeBinaryGenericMock("b1-tds-utf16", recReq, utf16Resp, recTS.Add(21*time.Second))
		if !genericRespEchoesForeignRecordedUUID(cand, liveReq) {
			t.Fatalf("B1: expected genericRespEchoesForeignRecordedUUID=true for UTF-16LE TDS request+response")
		}
		// Control: same UUID in liveReq -> NOT foreign.
		if genericRespEchoesForeignRecordedUUID(cand, recReq) {
			t.Fatalf("B1 control: expected genericRespEchoesForeignRecordedUUID=false when liveReq carries same UTF-16LE UUID")
		}
	})

	// B2: 300 list-only-ID writes returning distinct server-minted receipts
	// {"reservation_id":"res-N"} (NO echoed UUID!), both without date (listred)
	// and with today's date (listredd), gap & open.
	t.Run("b2_distinct_server_minted_receipts_list_only_ids", func(t *testing.T) {
		for _, withDate := range []bool{false, true} {
			dateTag := "nodate"
			if withDate {
				dateTag = "withdate"
			}
			mkReq := func(seq int, day string, flipped bool) []byte {
				a := fmt.Sprintf(`{"id":%q,"name":"alpha"}`, mkUUID("c94f82e1", seq*2+1))
				b := fmt.Sprintf(`{"id":%q,"name":"beta"}`, mkUUID("7d2e61b4", seq*2+2))
				items := a + "," + b
				if flipped {
					items = b + "," + a
				}
				if withDate {
					return []byte(fmt.Sprintf(`WRITE res {"op":"reserve","day":%q,"items":[%s]}`+"\n", day, items))
				}
				return []byte(fmt.Sprintf(`WRITE res {"op":"reserve","items":[%s]}`+"\n", items))
			}
			for _, outside := range []bool{true, false} {
				st := "open"
				if outside {
					st = "gap"
				}
				t.Run(dateTag+"_"+st, func(t *testing.T) {
					pool := make([]*models.Mock, 0, 300)
					bgNames := make(map[string]bool, 300)
					for i := 0; i < 300; i++ {
						nm := fmt.Sprintf("b2-res-%04d", i)
						ans := fmt.Sprintf(`{"reservation_id":"res-%d"}`+"\n", 2000000+i)
						pool = append(pool, makePlainLineGenericMock(nm, string(mkReq(i, "2026-12-27", false)), ans, recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
						bgNames[nm] = true
					}
					db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, sched, 1, outside)
					db.now = liveNow
					claimFn := func(cand *models.Mock) bool {
						db.mu.Lock()
						defer db.mu.Unlock()
						if db.usedNames[cand.Name] {
							return false
						}
						db.usedNames[cand.Name] = true
						return true
					}
					// 1. Recorded ID #150 (flipped order, moved date when withDate):
					// MUST serve b2-res-0150 (never b2-res-0000).
					live150 := mkReq(150, "2026-12-28", true)
					wCtx150, _ := withGenericShapeBucketStoreClaim(ctx, claimFn)
					m150, _, ref150, _, _, _, _ := matchOutsideChangedWritePool(
						wCtx150, zap.NewNop(), db, [][]byte{live150}, pool, !outside, "direct", "b2-150-"+dateTag+"-"+st, nil, nil, baseOpts,
					)
					if ref150 || m150 == nil || m150.Name != "b2-res-0150" {
						t.Fatalf("%s/%s recorded #150: got m=%v ref=%v, want b2-res-0150", dateTag, st, m150, ref150)
					}
					// 2. Brand-new never-recorded reservation IDs inside list:
					// MUST refuse (never return foreign res-2000000).
					liveNew := mkReq(9999, "2026-12-28", false)
					wCtxNew, _ := withGenericShapeBucketStoreClaim(ctx, claimFn)
					mNew, _, refNew, _, _, _, _ := matchOutsideChangedWritePool(
						wCtxNew, zap.NewNop(), db, [][]byte{liveNew}, pool, !outside, "direct", "b2-new-"+dateTag+"-"+st, nil, nil, baseOpts,
					)
					if !refNew || mNew != nil {
						t.Fatalf("%s/%s new list ID: got m=%v ref=%v, want refused (B2)", dateTag, st, mNew, refNew)
					}
				})
			}
		}
	})

	// concurrent equal callers on *heldScope/live store ->
	// 1 shared ShapeBucketIndex build; 2 distinct WorkerViews -> 2 isolated builds.
	t.Run("2332_200_equal_callers_1_build_vs_2_worker_views_2_builds", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 32)
		bg := make(map[string]bool, 32)
		for i := 0; i < 32; i++ {
			nm := fmt.Sprintf("w-rec-%02d", i)
			req := fmt.Sprintf("READ share {\"k\":\"v\",\"id\":%q,\"day\":\"2026-12-27\"}\n", mkUUID("e1000000", i+1))
			pool = append(pool, makePlainLineGenericMock(nm, req, "ans\n", recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond), false))
			bg[nm] = true
		}
		base := newSharedWriteScanKeptMockDB(nil, pool, bg, sched, 1, true)
		liveRaw := []byte(fmt.Sprintf("READ share {\"k\":\"v\",\"id\":%q,\"day\":\"2026-12-28\"}\n", mkUUID("e1000000", 1)))
		live, okL := ExtractGenericShapeBucketLive([][]byte{liveRaw}, liveRaw, nil, 0)
		if !okL {
			t.Fatalf("failed to extract live slots")
		}
		// 200 concurrent callers each wrapped in a distinct RoundScope (*heldScope)
		// sharing the same base store MUST produce exactly 1 ShapeBucketIndex build.
		type heldScopeWithGen struct {
			*sharedWriteScanKeptMockDB
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		idxPtrs := make([]*integrations.ShapeBucketIndex, 200)
		for c := 0; c < 200; c++ {
			wg.Add(1)
			go func(ci int) {
				defer wg.Done()
				<-start
				held := &heldScopeWithGen{sharedWriteScanKeptMockDB: base}
				idx, ok := getOrBuildGenericShapeBucketIndexMode(ctx, held, "v2332:held", live, false, nil, pool, nil)
				if ok {
					idxPtrs[ci] = idx
				}
			}(c)
		}
		close(start)
		wg.Wait()
		if idxPtrs[0] == nil {
			t.Fatalf("expected non-nil ShapeBucketIndex for heldScope callers")
		}
		for c := 1; c < 200; c++ {
			if idxPtrs[c] != idxPtrs[0] {
				t.Fatalf("caller %d got distinct index pointer %p != %p (200 equal callers MUST share 1 build)", c, idxPtrs[c], idxPtrs[0])
			}
		}

		// 2 distinct WorkerViews (each with its own OutsidePoolRevisionReader)
		// MUST NOT share each other's ShapeBucketIndex (2 isolated builds).
		viewA := newSharedWriteScanKeptMockDB(nil, pool[:16], bg, sched, 1, true)
		viewB := newSharedWriteScanKeptMockDB(nil, pool[16:], bg, sched, 1, true)
		idxA, okA := getOrBuildGenericShapeBucketIndexMode(ctx, viewA, "v2332:view", live, false, nil, pool[:16], nil)
		idxB, okB := getOrBuildGenericShapeBucketIndexMode(ctx, viewB, "v2332:view", live, false, nil, pool[16:], nil)
		if !okA || !okB || idxA == nil || idxB == nil {
			t.Fatalf("expected both WorkerViews to build indexes: okA=%v okB=%v", okA, okB)
		}
		if idxA == idxB {
			t.Fatalf("2 distinct WorkerViews MUST NOT share the same ShapeBucketIndex pointer")
		}
	})
}
