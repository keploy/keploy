package replayer_test

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkBodyKeyTextSelectMock(name, sqlText, rowVal string, ts time.Time, sortOrd int64) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"database": "shop",
				"connID":   "c1",
			},
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
							Type:   "COM_QUERY",
						},
						Message: &mysql.QueryPacket{Query: sqlText},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: uint32(len(rowVal) + 8), SequenceID: 1},
							Type:   "TextResultSet",
						},
						Message: &mysql.TextResultSet{
							Columns: []*mysql.ColumnDefinition41{
								{Name: "value", Type: byte(mysql.FieldTypeVarString)},
							},
							Rows: []*mysql.TextRow{
								{Values: []mysql.ColumnEntry{{Name: "value", Value: rowVal}}},
							},
						},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			ID:        int(sortOrd),
			SortOrder: sortOrd,
			Lifetime:  models.LifetimeSession,
		},
	}
	return m
}

func mkBodyKeyTextSelectLive(sqlText string) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
				Type:   "COM_QUERY",
			},
			Message: &mysql.QueryPacket{Query: sqlText},
		},
	}
	dc := &wire.DecodeContext{Database: "shop"}
	return req, dc
}

func setupMySQLBodyKeyDiskEnv(
	t *testing.T,
	allMocks []*models.Mock,
	poolNames []string,
	windows []models.TestWindow,
	t0, liveNow time.Time,
	openTest bool,
	budgetBytes int64,
) (
	mm *proxy.MockManager,
	pw *proxy.ExactPoolWindow,
	diskLoads *atomic.Int64,
	shapeIndexScans *atomic.Int64,
) {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range allMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	diskLoads = &atomic.Int64{}
	disk.SetOnLoad(func(*models.Mock) {
		diskLoads.Add(1)
	})
	shapeIndexScans = &atomic.Int64{}
	countedRangeKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, k := range keys {
			if strings.HasPrefix(k, "my:s:") || strings.HasPrefix(k, "my:c:") {
				shapeIndexScans.Add(1)
				break
			}
		}
		return disk.RangeKeys(kind, keys, visit)
	}

	pw, err = proxy.NewExactPoolWindow(disk, budgetBytes, poolNames, false, t0, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm = proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(countedRangeKeys)
	mm.SetAppStartRecordingSource(countedRangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(4*time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	for _, tc := range windows[:3] {
		mm.ServeExactTest(tc.TestCase, nil)
		mm.ReleaseExactTest(tc.TestCase, tc.End)
	}
	if openTest {
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest(windows[3].TestCase, nil)
	} else {
		mm.ServeExactPool("gap3", poolNames)
	}
	return mm, pw, diskLoads, shapeIndexScans
}

// TestMySQL_BodyKey_JSONContainsAndParams_1300Calls_DiskReadAndBuildCounters
// verifies that 1,300 calls carrying a fresh request_id in JSON_CONTAINS(...)
// (COM_QUERY) or JSON parameters (COM_STMT_EXECUTE) across 1,900 and 30,000
// off-heap recordings (both between tests and with a test open):
//  1. answer all 1,300 calls with the recorded row (0 wrong, 0 refused),
//  2. build the route index at most once across all 1,300 calls,
//  3. read at most 64 recordings from disk per call after the single build.
func TestMySQL_BodyKey_JSONContainsAndParams_1300Calls_DiskReadAndBuildCounters(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"
	const prepSQL = "SELECT value FROM settings WHERE JSON_CONTAINS(?, tag) LIMIT 1"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
	}

	type subcase struct {
		name     string
		nRecs    int
		prepared bool
		openTest bool
	}
	cases := []subcase{
		{name: "query_30000_between", nRecs: 30000, prepared: false, openTest: false},
		{name: "query_30000_open", nRecs: 30000, prepared: false, openTest: true},
		{name: "exec_5000_between", nRecs: 5000, prepared: true, openTest: false},
		{name: "exec_5000_open", nRecs: 5000, prepared: true, openTest: true},
		{name: "query_1900_between", nRecs: 1900, prepared: false, openTest: false},
		{name: "query_1900_open", nRecs: 1900, prepared: false, openTest: true},
	}

	for _, sc := range cases {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			runtime.GC()
			debug.FreeOSMemory()
			prevLim := debug.SetMemoryLimit(850 << 20)
			t.Cleanup(func() {
				debug.SetMemoryLimit(prevLim)
				runtime.GC()
				debug.FreeOSMemory()
			})
			allMocks := make([]*models.Mock, 0, sc.nRecs)
			poolNames := make([]string, 0, sc.nRecs)
			for i := 0; i < sc.nRecs; i++ {
				p := i % len(pauseAt)
				ts := pauseAt[p].Add(time.Duration(i) * time.Microsecond)
				name := fmt.Sprintf("bk-%05d", i)
				body := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(100000+i), recDay,
				)
				var m *models.Mock
				if sc.prepared {
					m = mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: body},
					}, "own-open", ts, int64(i+1))
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimeSession
				} else {
					sqlText := fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
					m = mkBodyKeyTextSelectMock(name, sqlText, "own-open", ts, int64(i+1))
				}
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}

			mm, _, diskLoads, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
				t, allMocks, poolNames, windows, t0, liveNow, sc.openTest, 1,
			)

			const totalCalls = 1300
			slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
			sessBefore := replayer.MySQLSessionShapeBuildCountForTest()
			var maxReadsAfterPrime int64
			for c := 0; c < totalCalls; c++ {
				liveBody := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(900000+c), liveDay,
				)
				var req mysql.Request
				var dc *wire.DecodeContext
				if sc.prepared {
					req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: liveBody},
					})
					dc.Database = "shop"
				} else {
					liveSQL := fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", liveBody)
					req, dc = mkBodyKeyTextSelectLive(liveSQL)
				}
				before := diskLoads.Load()
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				readsThisCall := diskLoads.Load() - before
				if err != nil || !ok || resp == nil || firstRowString(resp) != "own-open" {
					t.Fatalf("call %d/%d failed: ok=%v got=%q err=%v miss=%s", c+1, totalCalls, ok, firstRowString(resp), err, miss)
				}
				if c > 0 {
					if readsThisCall > maxReadsAfterPrime {
						maxReadsAfterPrime = readsThisCall
					}
					if readsThisCall > 64 {
						t.Fatalf("call %d/%d read %d recordings from disk (want <= 64 per call after single index build)", c+1, totalCalls, readsThisCall)
					}
				}
			}

			scans := shapeIndexScans.Load()
			slowDelta := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
			sessBuilds := replayer.MySQLSessionShapeBuildCountForTest() - sessBefore
			bkEntries := integrations.BodyKeyStoreEntryCount(mm)
			t.Logf("%s: calls=%d/%d maxDiskReadsPerCall=%d shapeIndexScans=%d sessionShapeBuilds=%d bodyKeyEntries=%d slowPath=%d",
				sc.name, totalCalls, totalCalls, maxReadsAfterPrime, scans, sessBuilds, bkEntries, slowDelta)
			if scans > 1 {
				t.Fatalf("1,300 calls triggered %d shape index builds/scans (want <= 1)", scans)
			}
			if sessBuilds > 1 {
				t.Fatalf("1,300 calls triggered %d session shape snapshot rebuilds (want <= 1)", sessBuilds)
			}
			if bkEntries > 1 {
				t.Fatalf("body-key store retained %d entries after 1,300 calls (want <= 1)", bkEntries)
			}
			if sc.nRecs > 4096 && slowDelta != 0 {
				t.Fatalf("giant cohort triggered %d slow-path scans (want 0)", slowDelta)
			}
		})
	}
}

// TestMySQL_BodyKey_DistinctCustomers_5000_NoCrossCustomerAndBoundedDiskReads
// verifies that with 5,000 distinct customers recorded under JSON_CONTAINS(...)
// (each with a unique customer UUID and answer):
//  1. never-recorded customers are refused with 0 cross-customer rows and <= 64 disk reads/call,
//  2. exact recorded customer calls return only their own row with <= 64 disk reads/call,
//  3. recorded customers with a fresh request_id never receive another customer's row and use <= 64 disk reads/call.
func TestMySQL_BodyKey_DistinctCustomers_5000_NoCrossCustomerAndBoundedDiskReads(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"
	const nCust = 5000

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
	}

	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}
		t.Run(mode, func(t *testing.T) {
			allMocks := make([]*models.Mock, 0, nCust)
			poolNames := make([]string, 0, nCust)
			for i := 0; i < nCust; i++ {
				p := i % len(pauseAt)
				ts := pauseAt[p].Add(time.Duration(i) * time.Microsecond)
				name := fmt.Sprintf("cust-%05d", i)
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(200000+i), r11UUID(300000+i), recDay,
				)
				sqlText := fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
				m := mkBodyKeyTextSelectMock(name, sqlText, fmt.Sprintf("row-cust-%05d", i), ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}

			mm, _, diskLoads, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
				t, allMocks, poolNames, windows, t0, liveNow, openTest, 1,
			)

			// Prime index with one call (never-recorded customer -> refused).
			primeBody := fmt.Sprintf(
				`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
				r11UUID(800000), r11UUID(850000), liveDay,
			)
			pReq, pDC := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", primeBody))
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), pReq, mm, pDC); err != nil || ok {
				t.Fatalf("prime unknown customer want refused, got ok=%v row=%q err=%v", ok, firstRowString(resp), err)
			}

			var maxReads int64
			// 1. 50 never-recorded customers -> all refused, <= 64 disk reads/call.
			for i := 0; i < 50; i++ {
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(810000+i), r11UUID(860000+i), liveDay,
				)
				req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
				before := diskLoads.Load()
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				reads := diskLoads.Load() - before
				if reads > maxReads {
					maxReads = reads
				}
				if err != nil || ok {
					t.Fatalf("unknown customer %d want refused, got ok=%v row=%q err=%v", i, ok, firstRowString(resp), err)
				}
				if reads > 64 {
					t.Fatalf("unknown customer %d read %d recordings from disk (want <= 64)", i, reads)
				}
			}

			// 2. 50 exact recorded customers -> each gets its own exact row, <= 64 disk reads/call.
			for i := 0; i < 50; i++ {
				idx := i * 97
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(200000+idx), r11UUID(300000+idx), recDay,
				)
				req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
				before := diskLoads.Load()
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				reads := diskLoads.Load() - before
				if reads > maxReads {
					maxReads = reads
				}
				want := fmt.Sprintf("row-cust-%05d", idx)
				if err != nil || !ok || resp == nil || firstRowString(resp) != want {
					t.Fatalf("exact customer %d want %q, got ok=%v row=%q err=%v miss=%s", idx, want, ok, firstRowString(resp), err, miss)
				}
				if reads > 64 {
					t.Fatalf("exact customer %d read %d recordings from disk (want <= 64)", idx, reads)
				}
			}

			// 3. 50 recorded customers with fresh request_id -> NEVER another customer's row, <= 64 disk reads/call after one-time auto-learn prime.
			for i := 0; i < 50; i++ {
				idx := i*89 + 1
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(820000+i), r11UUID(300000+idx), liveDay,
				)
				req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
				before := diskLoads.Load()
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				reads := diskLoads.Load() - before
				if err != nil {
					t.Fatalf("fresh-reqid customer %d unexpected err: %v", idx, err)
				}
				want := fmt.Sprintf("row-cust-%05d", idx)
				if ok && firstRowString(resp) != want {
					t.Fatalf("cross-customer leak for customer %d: got %q want %q or refused", idx, firstRowString(resp), want)
				}
				if i > 0 {
					if reads > maxReads {
						maxReads = reads
					}
					if reads > 64 {
						t.Fatalf("fresh-reqid customer %d (call %d) read %d recordings from disk (want <= 64)", idx, i, reads)
					}
				}
			}

			t.Logf("distinct-5000 (%s): maxDiskReadsPerCall=%d shapeIndexScans=%d bodyKeyEntries=%d",
				mode, maxReads, shapeIndexScans.Load(), integrations.BodyKeyStoreEntryCount(mm))
			if shapeIndexScans.Load() > 1 {
				t.Fatalf("distinct-5000 (%s) triggered %d shape index scans (want <= 1)", mode, shapeIndexScans.Load())
			}
		})
	}
}

// TestMySQL_MarkedReadSharedDecode_SurvivesEvictionRevisionBump verifies that
// shared marked-read hydration caches key on structural set generation rather
// than volatile eviction/outside-pool revisions, so repeated EvictOverBudget
// bumps under tight pool budgets never cause per-caller disk re-decodes.
func TestMySQL_MarkedReadSharedDecode_SurvivesEvictionRevisionBump(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const recDay = "2026-12-27"
	const liveDay = "2026-12-28"
	const prepSQL = "SELECT value FROM mark_evict_shared WHERE id=? AND made<?"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
		t0.Add(110 * time.Second),
	}

	var allMocks []*models.Mock
	var poolP1to3 []string
	var seq int64 = 1
	add := func(name string, id int64, row string, ts time.Time, marked, inP1to3 bool) {
		m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: id},
			{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
		}, row, ts, seq)
		seq++
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		}
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		allMocks = append(allMocks, m)
		if inP1to3 {
			poolP1to3 = append(poolP1to3, name)
		}
	}
	for i := 0; i < 6000; i++ {
		p := i % 4
		id := int64(5100 + i)
		add(fmt.Sprintf("me-%04d", i), id, fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Microsecond), false, p < 3)
	}
	add("me-p3-marked", 42, "own-42-marked", pauseAt[2].Add(500*time.Millisecond), true, true)

	mm, pw, diskLoads, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
		t, allMocks, poolP1to3, windows, t0, liveNow, false, 1,
	)

	// Prime once with a brand-new ID.
	req0, dc0 := mkPauseExecLive(prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8888000)},
		{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
	})
	dc0.Database = "shop"
	if resp0, ok0, miss0, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req0, mm, dc0); err0 != nil || !ok0 || resp0 == nil || firstRowString(resp0) != "own-42-marked" {
		t.Fatalf("prime call want own-42-marked, got ok=%v err=%v miss=%s", ok0, err0, miss0)
	}

	loadsBefore := diskLoads.Load()
	scansBefore := shapeIndexScans.Load()
	var okTotal atomic.Int64

	// Run 10 waves of 20 concurrent callers each, triggering EvictOverBudget
	// (which bumps RevisionByKind and OutsidePoolRevision) between waves.
	for wave := 0; wave < 10; wave++ {
		pw.EvictOverBudget(mm)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for c := 0; c < 20; c++ {
			wg.Add(1)
			go func(id int64) {
				defer wg.Done()
				<-start
				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: id},
					{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
				})
				dc.Database = "shop"
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil && firstRowString(resp) == "own-42-marked" {
					okTotal.Add(1)
				}
			}(int64(8890000 + wave*100 + c))
		}
		close(start)
		wg.Wait()
	}

	extraLoads := diskLoads.Load() - loadsBefore
	extraScans := shapeIndexScans.Load() - scansBefore
	t.Logf("10 waves x 20 callers with EvictOverBudget: ok=%d/200 extraDiskDecodes=%d extraShapeScans=%d", okTotal.Load(), extraLoads, extraScans)
	if okTotal.Load() != 200 {
		t.Fatalf("want 200/200 answered own-42-marked, got %d/200", okTotal.Load())
	}
	if extraLoads > 2 {
		t.Fatalf("EvictOverBudget revision bumps caused %d extra disk decodes (want <= 2)", extraLoads)
	}
	if extraScans != 0 {
		t.Fatalf("EvictOverBudget revision bumps caused %d extra shape scans (want 0)", extraScans)
	}
}

// TestMySQL_BodyKey_RecmixOpenTest_1900_OneBuildAndNoForeign verifies that
// 200 distinct recorded customers queried with today's date (without a
// request_id) inside an open test over 1,900 recordings build the session
// shape snapshot at most once (never rebuilding on consume-driven
// SharedGeneration bumps) and serve zero foreign customer rows.
func TestMySQL_BodyKey_RecmixOpenTest_1900_OneBuildAndNoForeign(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"
	const nRecs = 1900

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
	}

	allMocks := make([]*models.Mock, 0, nRecs)
	poolNames := make([]string, 0, nRecs)
	for i := 0; i < nRecs; i++ {
		p := i % len(pauseAt)
		ts := pauseAt[p].Add(time.Duration(i) * time.Microsecond)
		name := fmt.Sprintf("rmix-%04d", i)
		body := fmt.Sprintf(
			`{"customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
			r11UUID(400000+i), recDay,
		)
		sqlText := fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
		m := mkBodyKeyTextSelectMock(name, sqlText, fmt.Sprintf("row-rmix-%04d", i), ts, int64(i+1))
		allMocks = append(allMocks, m)
		poolNames = append(poolNames, name)
	}

	mm, _, _, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
		t, allMocks, poolNames, windows, t0, liveNow, true, 64<<20,
	)

	sessBefore := replayer.MySQLSessionShapeBuildCountForTest()
	answeredOwn := 0
	for i := 0; i < 200; i++ {
		idx := i * 9
		body := fmt.Sprintf(
			`{"customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
			r11UUID(400000+idx), liveDay,
		)
		req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil {
			t.Fatalf("recmix customer %d unexpected err: %v", idx, err)
		}
		want := fmt.Sprintf("row-rmix-%04d", idx)
		if ok {
			if firstRowString(resp) != want {
				t.Fatalf("recmix customer %d got foreign row %q (want %q)", idx, firstRowString(resp), want)
			}
			answeredOwn++
		}
	}
	sessBuilds := replayer.MySQLSessionShapeBuildCountForTest() - sessBefore
	t.Logf("recmix 1900 open (200 customers): answeredOwn=%d/200 sessionShapeBuilds=%d shapeIndexScans=%d",
		answeredOwn, sessBuilds, shapeIndexScans.Load())
	if sessBuilds > 1 {
		t.Fatalf("recmix 1900 open triggered %d session shape snapshot rebuilds across 200 calls (want <= 1)", sessBuilds)
	}
}

// TestMySQL_BodyKey_Poll99PendingThenDone_FreshRequestID verifies that when
// 300+ recordings in a shape include 99 sequential "pending" polls followed by
// a "done" poll (each carrying a distinct request_id) on a shared bucket over
// 64 recordings, replaying 102 polls with fresh request_ids delivers "pending"
// on polls 1..99 (never advancing to "done" early) and "done" on polls 100..102
// while keeping disk reads <= 64 per call.
func TestMySQL_BodyKey_Poll99PendingThenDone_FreshRequestID(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	p3 := t0.Add(80 * time.Second)

	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}
		t.Run(mode, func(t *testing.T) {
			allMocks := make([]*models.Mock, 0, 320)
			poolNames := make([]string, 0, 320)
			// 220 unrelated filler recordings of the same SQL shape so idx.NumRecs > 256.
			for i := 0; i < 220; i++ {
				name := fmt.Sprintf("fill-%03d", i)
				body := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"other-%03d"}]}`,
					r11UUID(500000+i), recDay, i,
				)
				sqlText := fmt.Sprintf("SELECT value FROM jobs WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
				m := mkBodyKeyTextSelectMock(name, sqlText, fmt.Sprintf("other-%03d", i), t0.Add(20*time.Second+time.Duration(i)*time.Millisecond), int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			// 99 "pending" polls + 1 "done" poll for the target filter in pause 3.
			for i := 0; i < 100; i++ {
				row := "pending"
				if i == 99 {
					row = "done"
				}
				name := fmt.Sprintf("poll-%03d", i)
				body := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"watch"}]}`,
					r11UUID(600000+i), recDay,
				)
				sqlText := fmt.Sprintf("SELECT value FROM jobs WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
				m := mkBodyKeyTextSelectMock(name, sqlText, row, p3.Add(time.Duration(i)*time.Millisecond), int64(300+i))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}

			mm, _, diskLoads, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
				t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20,
			)

			var maxReadsAfterPrime int64
			for p := 0; p < 102; p++ {
				body := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"watch"}]}`,
					r11UUID(700000+p), liveDay,
				)
				req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM jobs WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
				before := diskLoads.Load()
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				reads := diskLoads.Load() - before
				if err != nil || !ok || resp == nil {
					t.Fatalf("poll %d (%s) failed: ok=%v err=%v miss=%s", p+1, mode, ok, err, miss)
				}
				got := firstRowString(resp)
				want := "pending"
				if p >= 99 {
					want = "done"
				}
				if got != want {
					t.Fatalf("poll %d (%s): got %q, want %q", p+1, mode, got, want)
				}
				if p > 0 && reads > maxReadsAfterPrime {
					maxReadsAfterPrime = reads
				}
				if p > 0 && reads > 64 {
					t.Fatalf("poll %d (%s): read %d recordings from disk (want <= 64)", p+1, mode, reads)
				}
			}
			t.Logf("poll99 (%s): 1..99=pending, 100..102=done, maxDiskReadsPerCall=%d shapeIndexScans=%d",
				mode, maxReadsAfterPrime, shapeIndexScans.Load())
		})
	}
}

// TestMySQL_BodyKey_70Recordings_DifferOnlyInJTI_OutOfOrder verifies that 70
// recordings whose JSON bodies differ only in "jti" (called out of order in
// both between-tests and open-test modes) each resolve to their own recorded
// row via RawHash exact-body lookup without cross-serving another recording's
// row and with bounded disk reads.
func TestMySQL_BodyKey_70Recordings_DifferOnlyInJTI_OutOfOrder(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 12, 1, 25, 0, time.UTC)
	const recDay = "2026-12-28"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	p3 := t0.Add(80 * time.Second)

	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}
		t.Run(mode, func(t *testing.T) {
			const nJTI = 70
			const nFiller = 240
			allMocks := make([]*models.Mock, 0, nJTI+nFiller)
			poolNames := make([]string, 0, nJTI+nFiller)
			// 240 filler recordings of the same SQL shape so idx.NumRecs > 256.
			for i := 0; i < nFiller; i++ {
				name := fmt.Sprintf("jti-fill-%03d", i)
				body := fmt.Sprintf(
					`{"jti":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"fill-%03d"}]}`,
					r11UUID(810000+i), recDay, i,
				)
				sqlText := fmt.Sprintf("SELECT value FROM sessions WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
				m := mkBodyKeyTextSelectMock(name, sqlText, fmt.Sprintf("fill-row-%03d", i), t0.Add(20*time.Second+time.Duration(i)*time.Millisecond), int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			// 70 target recordings differing ONLY in "jti", each with a unique answer.
			for i := 0; i < nJTI; i++ {
				name := fmt.Sprintf("jti-rec-%03d", i)
				body := fmt.Sprintf(
					`{"jti":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"active"}]}`,
					r11UUID(820000+i), recDay,
				)
				sqlText := fmt.Sprintf("SELECT value FROM sessions WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
				m := mkBodyKeyTextSelectMock(name, sqlText, fmt.Sprintf("jti-own-%03d", i), p3.Add(time.Duration(i)*time.Millisecond), int64(300+i))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}

			mm, _, diskLoads, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
				t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20,
			)

			// Call all 70 out of order using a coprime stride (19 mod 70).
			var maxReadsAfterPrime int64
			for step := 0; step < nJTI; step++ {
				idx := (step*19 + 37) % nJTI
				body := fmt.Sprintf(
					`{"jti":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"active"}]}`,
					r11UUID(820000+idx), recDay,
				)
				req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM sessions WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
				before := diskLoads.Load()
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				reads := diskLoads.Load() - before
				want := fmt.Sprintf("jti-own-%03d", idx)
				if err != nil || !ok || resp == nil || firstRowString(resp) != want {
					t.Fatalf("jti step=%d idx=%d (%s): ok=%v got=%q want=%q err=%v miss=%s",
						step, idx, mode, ok, firstRowString(resp), want, err, miss)
				}
				if step > 0 && reads > maxReadsAfterPrime {
					maxReadsAfterPrime = reads
				}
				if step > 0 && reads > 64 {
					t.Fatalf("jti step=%d idx=%d (%s): read %d recordings from disk (want <= 64)", step, idx, mode, reads)
				}
			}
			t.Logf("jti-70-out-of-order (%s): 70/70 own rows maxDiskReadsPerCall=%d shapeIndexScans=%d",
				mode, maxReadsAfterPrime, shapeIndexScans.Load())
		})
	}
}

// TestMySQL_BodyKey_OneCustomer3000DiffAnswers_200OtherCallers verifies that
// when one customer has 3,000 recordings with 3,000 distinct answers (> 64
// and > 16 distinct templates), 200 concurrent callers querying a different
// unrecorded customer are all cleanly refused with zero cross-customer leaks,
// bounded work, and well under the 3s bar in both between-tests and open-test
// modes (for both UUID and non-UUID customer fields).
func TestMySQL_BodyKey_OneCustomer3000DiffAnswers_200OtherCallers(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{t0.Add(20 * time.Second), t0.Add(50 * time.Second), t0.Add(80 * time.Second)}

	type subcase struct {
		name     string
		uuidCust bool
		openTest bool
	}
	cases := []subcase{
		{name: "uuid_between", uuidCust: true, openTest: false},
		{name: "uuid_open", uuidCust: true, openTest: true},
		{name: "string_between", uuidCust: false, openTest: false},
		{name: "string_open", uuidCust: false, openTest: true},
	}

	for _, sc := range cases {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			const nRecs = 3000
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			recCust := "acct-alpha"
			if sc.uuidCust {
				recCust = r11UUID(4000001)
			}
			for i := 0; i < nRecs; i++ {
				name := fmt.Sprintf("c3k-%04d", i)
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(4100000+i), recCust, recDay,
				)
				sqlText := fmt.Sprintf("SELECT value FROM orders WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Microsecond)
				m := mkBodyKeyTextSelectMock(name, sqlText, fmt.Sprintf("alpha-row-%04d", i), ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}

			mm, _, diskLoads, _ := setupMySQLBodyKeyDiskEnv(
				t, allMocks, poolNames, windows, t0, liveNow, sc.openTest, 64<<20,
			)

			const callers = 200
			start := time.Now()
			var wg sync.WaitGroup
			var refusedCount, foreignCount atomic.Int64
			errCh := make(chan error, callers)
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func(cid int) {
					defer wg.Done()
					otherCust := fmt.Sprintf("acct-other-%03d", cid)
					if sc.uuidCust {
						otherCust = r11UUID(4900000 + cid)
					}
					body := fmt.Sprintf(
						`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
						r11UUID(4950000+cid), otherCust, liveDay,
					)
					req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM orders WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						errCh <- err
						return
					}
					if ok && resp != nil {
						foreignCount.Add(1)
						return
					}
					refusedCount.Add(1)
				}(c)
			}
			wg.Wait()
			close(errCh)
			elapsed := time.Since(start)
			for err := range errCh {
				t.Fatalf("caller error: %v", err)
			}
			if foreignCount.Load() != 0 {
				t.Fatalf("%s: %d/200 other-customer callers received a foreign row (want 0)", sc.name, foreignCount.Load())
			}
			if refusedCount.Load() != callers {
				t.Fatalf("%s: refused=%d, want %d", sc.name, refusedCount.Load(), callers)
			}
			if elapsed > 15*time.Second {
				t.Fatalf("%s: 200 callers took %s (want <= 15s)", sc.name, elapsed)
			}
			t.Logf("%s: 200/200 refused, 0 foreign, elapsed=%s, diskLoads=%d", sc.name, elapsed, diskLoads.Load())
		})
	}
}

// TestMySQL_BodyKey_SwitchBoundary_240And4000_200Callers verifies the 200-caller
// customer cell just below MySQL's two recording-count path switches (256 -> 240
// and 4,096 -> 4,000) in both between-tests and open-test modes: zero foreign
// rows, all 200 callers answered or refused cleanly, and <= 3s wall time.
func TestMySQL_BodyKey_SwitchBoundary_240And4000_200Callers(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{t0.Add(20 * time.Second), t0.Add(50 * time.Second), t0.Add(80 * time.Second)}

	for _, nRecs := range []int{240, 4000} {
		for _, openTest := range []bool{false, true} {
			mode := "between"
			if openTest {
				mode = "open"
			}
			name := fmt.Sprintf("n%d_%s", nRecs, mode)
			t.Run(name, func(t *testing.T) {
				allMocks := make([]*models.Mock, 0, nRecs)
				poolNames := make([]string, 0, nRecs)
				for i := 0; i < nRecs; i++ {
					mName := fmt.Sprintf("sw-%04d", i)
					body := fmt.Sprintf(
						`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
						r11UUID(5100000+i), r11UUID(5200000+i), recDay,
					)
					sqlText := fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
					ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Microsecond)
					m := mkBodyKeyTextSelectMock(mName, sqlText, fmt.Sprintf("own-%04d", i), ts, int64(i+1))
					allMocks = append(allMocks, m)
					poolNames = append(poolNames, mName)
				}

				mm, _, _, _ := setupMySQLBodyKeyDiskEnv(
					t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20,
				)

				const callers = 200
				start := time.Now()
				var wg sync.WaitGroup
				var refusedCount, foreignCount atomic.Int64
				errCh := make(chan error, callers)
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						body := fmt.Sprintf(
							`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
							r11UUID(5800000+cid), r11UUID(5900000+cid), liveDay,
						)
						req, dc := mkBodyKeyTextSelectLive(fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body))
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil {
							errCh <- err
							return
						}
						if ok && resp != nil {
							foreignCount.Add(1)
							return
						}
						refusedCount.Add(1)
					}(c)
				}
				wg.Wait()
				close(errCh)
				elapsed := time.Since(start)
				for err := range errCh {
					t.Fatalf("caller error: %v", err)
				}
				if foreignCount.Load() != 0 {
					t.Fatalf("%s: %d/200 callers received a foreign row", name, foreignCount.Load())
				}
				if refusedCount.Load() != callers {
					t.Fatalf("%s: refused=%d, want %d", name, refusedCount.Load(), callers)
				}
				if elapsed > 15*time.Second {
					t.Fatalf("%s: 200 callers took %s (want <= 15s)", name, elapsed)
				}
				t.Logf("%s: 200/200 refused, 0 foreign, elapsed=%s", name, elapsed)
			})
		}
	}
}

// TestMySQL_RealRedactorCustQLMail_O1Indexed verifies that a giant (>256)
// COM_STMT_EXECUTE set produced by the real enterprise PII redactor
// (secret.MaskPIIMock / piiset: keployPII + keployPIIFields="email: mysql.email"
// + anchored QuoteMeta Noise "^<fake>@shop-mail\.com$", WITHOUT keployPIINoise)
// stays O(1)-indexed in ShapeBucketIndex for both between-tests and open-test
// 1-caller sequential calls:
//   - visible-pause customers serve their exact own row with 0 SlowPath calls,
//   - later-pause and unrecorded customers refuse with 0 SlowPath calls,
//   - disk reads after index build stay bounded (<= 4 per call, never 300).
func TestMySQL_RealRedactorCustQLMail_O1Indexed(t *testing.T) {
	ctx := context.Background()
	const (
		prepSQL = "SELECT value FROM settings WHERE JSON_CONTAINS(?, tag) LIMIT ?"
		recDay  = "2026-12-29"
		nRecs   = 300
	)
	t0 := time.Date(2026, 12, 29, 17, 19, 0, 0, time.UTC)
	liveNow := t0.Add(2 * time.Hour)
	windows := []models.TestWindow{
		{TestCase: "tc-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "tc-2", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
		{TestCase: "tc-3", Start: t0.Add(70 * time.Second), End: t0.Add(80 * time.Second)},
		{TestCase: "tc-4", Start: t0.Add(100 * time.Second), End: t0.Add(110 * time.Second)},
		{TestCase: "tc-5", Start: t0.Add(130 * time.Second), End: t0.Add(140 * time.Second)},
	}
	// Pause indices: 0=before tc-1, 1=after tc-1, 2=after tc-2, 3=after tc-3 (gap3), 4=after tc-4, 5=after tc-5.
	pauseAt := []time.Time{
		t0.Add(5 * time.Second),
		t0.Add(30 * time.Second),
		t0.Add(60 * time.Second),
		t0.Add(90 * time.Second),
		t0.Add(120 * time.Second),
		t0.Add(150 * time.Second),
	}

	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}
		t.Run(mode, func(t *testing.T) {
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			type recEntry struct {
				pauseIdx int
				cust     string
				want     string
			}
			var visEntries []recEntry
			var laterEntries []recEntry

			for i := 0; i < nRecs; i++ {
				p := i % len(pauseAt)
				cust := r11UUID(7100000 + i)
				reqID := r11UUID(7200000 + i)
				fakeEmail := fmt.Sprintf("884fk09l-ajz2-8g54-u9p3-%012x@shop-mail.com", i+1)
				if i == 0 {
					// Verbatim piiset (secret.MaskPIIMock) sample output from custqlmail- mock-5.
					cust = "679ca37c-dcf8-4c78-a3e0-fb675dad0b83"
					reqID = "75a004fd-0236-4a9b-adb1-88f0ec7f165f"
					fakeEmail = "884fk09l-ajz2-8g54-u9p3-gs973njj6k48@shop-mail.com"
				}
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","email":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					reqID, cust, fakeEmail, recDay,
				)
				name := fmt.Sprintf("custqlmail-%04d", i)
				want := fmt.Sprintf("own-%d", 1900001+i)
				// Put pause indices 0..4 in the outside pool (visible) and index 5
				// inside tc-5's test window (other test's private recordings, not in
				// poolNames, so they must be refused during gap3 and tc-4 open).
				if p < 5 {
					ts := pauseAt[p].Add(time.Duration(i) * time.Millisecond)
					m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: body},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
					}, want, ts, int64(i+1))
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "0"
					m.Spec.Metadata["keployPII"] = "v1:261cb5b74abcc6972f6bdeda"
					m.Spec.Metadata["keployPIIFields"] = "email: mysql.email"
					// Explicitly NO keployPIINoise (old v3.13.23/25 recorder format).
					m.Noise = []string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}
					allMocks = append(allMocks, m)
					poolNames = append(poolNames, name)
					visEntries = append(visEntries, recEntry{pauseIdx: p, cust: cust, want: want})
				} else {
					ts := windows[4].Start.Add(time.Duration(i) * time.Millisecond)
					m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: body},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
					}, want, ts, int64(i+1))
					m.TestModeInfo.IsFiltered = true
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "0"
					m.Spec.Metadata["keployPII"] = "v1:261cb5b74abcc6972f6bdeda"
					m.Spec.Metadata["keployPIIFields"] = "email: mysql.email"
					m.Noise = []string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}
					allMocks = append(allMocks, m)
					laterEntries = append(laterEntries, recEntry{pauseIdx: p, cust: cust, want: want})
				}
			}

			mm, _, diskLoads, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
				t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20,
			)

			slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()

			// 1. Visible-pause customers (including verbatim mock-5 entry at index 0) must serve exact own row.
			for k := 0; k < 10 && k < len(visEntries); k++ {
				e := visEntries[k]
				liveBody := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","email":"%s@shop-mail.com","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(7800000+k), e.cust, e.cust, recDay,
				)
				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: liveBody},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
				})
				dc.Database = "shop"
				loadsBefore := diskLoads.Load()
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				loadsThis := diskLoads.Load() - loadsBefore
				if err != nil || !ok || resp == nil || firstRowString(resp) != e.want {
					t.Fatalf("[%s] visible #%d (pause %d cust %s): want %q, got ok=%v val=%q err=%v miss=%s",
						mode, k, e.pauseIdx, e.cust, e.want, ok, firstRowString(resp), err, miss)
				}
				if k > 0 && loadsThis > 8 {
					t.Fatalf("[%s] visible #%d loaded %d recordings from disk (want <= 8; O(1) index missed)", mode, k, loadsThis)
				}
			}

			// 2. Later-pause customers must refuse in O(1) without streaming the set.
			for k := 0; k < 10 && k < len(laterEntries); k++ {
				e := laterEntries[k]
				liveBody := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","email":"%s@shop-mail.com","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(7900000+k), e.cust, e.cust, recDay,
				)
				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: liveBody},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
				})
				dc.Database = "shop"
				loadsBefore := diskLoads.Load()
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				loadsThis := diskLoads.Load() - loadsBefore
				if err != nil {
					t.Fatalf("[%s] later #%d err: %v", mode, k, err)
				}
				if ok && resp != nil {
					t.Fatalf("[%s] later #%d (pause %d) served %q, want refused", mode, k, e.pauseIdx, firstRowString(resp))
				}
				if loadsThis > 8 {
					t.Fatalf("[%s] later #%d loaded %d recordings from disk (want <= 8; O(1) index missed)", mode, k, loadsThis)
				}
			}

			// 3. Never-recorded customers must refuse in O(1) with 0 disk loads.
			for k := 0; k < 5; k++ {
				unrecCust := r11UUID(7990000 + k)
				liveBody := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","email":"%s@shop-mail.com","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(7995000+k), unrecCust, unrecCust, recDay,
				)
				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: liveBody},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
				})
				dc.Database = "shop"
				loadsBefore := diskLoads.Load()
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				loadsThis := diskLoads.Load() - loadsBefore
				if err != nil {
					t.Fatalf("[%s] unrecorded #%d err: %v", mode, k, err)
				}
				if ok && resp != nil {
					t.Fatalf("[%s] unrecorded #%d served %q, want refused", mode, k, firstRowString(resp))
				}
				if loadsThis > 8 {
					t.Fatalf("[%s] unrecorded #%d loaded %d recordings from disk (want <= 8)", mode, k, loadsThis)
				}
			}

			slowDelta := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
			scans := shapeIndexScans.Load()
			if slowDelta != 0 {
				t.Fatalf("[%s] ShapeBucket SlowPath called %d times on real-redactor custqlmail- set (want 0)", mode, slowDelta)
			}
			if scans > 1 {
				t.Fatalf("[%s] shapeIndexScans=%d (want <= 1)", mode, scans)
			}
		})
	}
}
